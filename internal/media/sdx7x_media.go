//go:build linux

package media

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const DefaultSDX7xBridgePath = "/usr/libexec/sdx7x-audio-bridge"

// SDX7xProvider implements media.Provider for Qualcomm SDX7x (ZTE TopFlow
// MU5252 / SDX75) using the AudioReach AGM/TinyALSA bridge subprocess.
// It enforces profile validation unless AllowUnvalidated (--media-trial) is set.
type SDX7xProvider struct {
	Tap              func(slot int, uplink bool, pcm []int16)
	AllowUnvalidated bool
	ProfilePath      string
	Listen           string
	BoardPath        string
	BridgePath       string
	ReadyCheck       func() error
	BridgeCommand    func(ctx context.Context, p Profile, slot int) (*exec.Cmd, error)

	mu     sync.Mutex
	active bool
}

func (s *SDX7xProvider) loadProfile() (Profile, error) {
	var p Profile
	f, err := os.Open(s.ProfilePath)
	if err != nil {
		return p, errors.New("media_profile_not_ready")
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, 32768))
	d.DisallowUnknownFields()
	if d.Decode(&p) != nil {
		return p, errors.New("invalid_media_profile")
	}
	if d.Decode(new(any)) != io.EOF {
		return p, errors.New("invalid_media_profile")
	}
	if p.Version != 1 || (!p.Validated && !s.AllowUnvalidated) || strings.TrimSpace(p.Evidence) == "" {
		return p, errors.New("media_profile_not_validated")
	}
	boardPath := s.BoardPath
	if boardPath == "" {
		boardPath = "/proc/device-tree/compatible"
	}
	compatible, err := os.ReadFile(boardPath)
	if err != nil {
		return p, errors.New("media_board_unavailable")
	}
	matched := false
	for _, v := range strings.Split(string(compatible), "\x00") {
		if v == p.Compatible && v != "" {
			matched = true
			break
		}
	}
	if !matched {
		return p, errors.New("media_profile_board_mismatch")
	}
	if err := validateSDX7xProfile(p); err != nil {
		return p, err
	}
	return p, nil
}

func (s *SDX7xProvider) Ready() error {
	if _, err := s.loadProfile(); err != nil {
		return err
	}
	if s.ReadyCheck != nil {
		if err := s.ReadyCheck(); err != nil {
			return err
		}
	}
	if s.BridgeCommand == nil {
		bridge := s.BridgePath
		if bridge == "" {
			bridge = DefaultSDX7xBridgePath
		}
		if _, err := os.Stat(bridge); err != nil {
			return errors.New("sdx7x_audio_bridge_missing")
		}
	}
	return nil
}

// RecordingReady reports the bridge's isolated incall downlink capture
// (PAL voice-call record taps the caller's audio every session). The UNISOC
// VBC capture selector has no equivalent on this platform.
func (s *SDX7xProvider) RecordingReady() error {
	return s.Ready()
}

func (s *SDX7xProvider) Reserve(ctx context.Context, sim int, peer net.IP) (Stream, error) {
	if sim < 0 || sim > 1 {
		return nil, errors.New("invalid_sim_slot")
	}
	p, err := s.loadProfile()
	if err != nil {
		return nil, err
	}
	if s.ReadyCheck != nil {
		if err := s.ReadyCheck(); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	if s.active {
		s.mu.Unlock()
		return nil, errors.New("media_busy")
	}
	s.active = true
	s.mu.Unlock()

	host := "0.0.0.0"
	if s.Listen != "" {
		if h, _, e := net.SplitHostPort(s.Listen); e == nil && h != "" {
			host = h
		}
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(host), Port: 0})
	if err != nil {
		s.release()
		return nil, err
	}
	return &sdx7xSession{
		provider: s,
		profile:  p,
		sim:      sim,
		conn:     conn,
		peerIP:   peer,
		tap:      s.Tap,
		stopCh:   make(chan struct{}),
	}, nil
}

func (s *SDX7xProvider) release() {
	s.mu.Lock()
	s.active = false
	s.mu.Unlock()
}

// ReservePCM implements media.PCMProvider so Web Phone (WebRTC), Voicemail, and
// Call Recordings share the exact same exclusive SDX75 AudioReach bridge.
func (s *SDX7xProvider) ReservePCM(ctx context.Context, sim int) (PCMStream, error) {
	if sim < 0 || sim > 1 {
		return nil, errors.New("invalid_sim_slot")
	}
	p, err := s.loadProfile()
	if err != nil {
		return nil, err
	}
	if s.ReadyCheck != nil {
		if err := s.ReadyCheck(); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	if s.active {
		s.mu.Unlock()
		return nil, errors.New("media_busy")
	}
	s.active = true
	s.mu.Unlock()

	return &sdx7xSession{
		provider: s,
		profile:  p,
		sim:      sim,
		tap:      s.Tap,
		pcmMode:  true,
		uplink:   make(chan []int16, 16),
		downlink: make(chan []int16, 16),
		stopCh:   make(chan struct{}),
	}, nil
}

type sdx7xSession struct {
	provider *SDX7xProvider
	profile  Profile
	sim      int
	conn     *net.UDPConn
	peerIP   net.IP
	tap      func(slot int, uplink bool, pcm []int16)
	pcmMode  bool
	uplink   chan []int16
	downlink chan []int16

	mu               sync.Mutex
	remote           *net.UDPAddr
	remoteLearned    bool
	telephoneEventPT int
	started          bool
	closed           bool
	cmd              *exec.Cmd
	cancel               context.CancelFunc
	stopCh               chan struct{}
	wg                   sync.WaitGroup
	earlyMedia           atomic.Bool
	earlyMediaHeard      atomic.Bool
	earlyMediaMu         sync.Mutex
	earlyMediaCB         func()
	earlyMediaOnce       sync.Once
	captureFrames        atomic.Uint64
	captureNonzeroFrames atomic.Uint64
}

func (s *sdx7xSession) SetEarlyMedia(early bool) { s.earlyMedia.Store(early) }

func (s *sdx7xSession) SetEarlyMediaCallback(fn func()) {
	s.earlyMediaMu.Lock()
	s.earlyMediaCB = fn
	s.earlyMediaMu.Unlock()
}

func (s *sdx7xSession) CaptureProgress() (uint64, uint64) {
	return s.captureFrames.Load(), s.captureNonzeroFrames.Load()
}

func (s *sdx7xSession) observeDownlinkFrame(nonzero bool) bool {
	if nonzero {
		s.captureNonzeroFrames.Add(1)
		if s.earlyMedia.Load() {
			s.earlyMediaHeard.Store(true)
			s.earlyMediaOnce.Do(func() {
				s.earlyMediaMu.Lock()
				cb := s.earlyMediaCB
				s.earlyMediaMu.Unlock()
				if cb != nil {
					go cb()
				}
			})
		}
	}
	s.captureFrames.Add(1)
	return !(s.earlyMedia.Load() && !s.earlyMediaHeard.Load())
}

func (s *sdx7xSession) Port() int {
	if s.conn == nil {
		return 0
	}
	return s.conn.LocalAddr().(*net.UDPAddr).Port
}

func (s *sdx7xSession) Uplink() chan<- []int16   { return s.uplink }
func (s *sdx7xSession) Downlink() <-chan []int16 { return s.downlink }

func (s *sdx7xSession) SetPeer(offer Offer) {
	s.mu.Lock()
	s.remote = offer.Address
	s.remoteLearned = false
	s.telephoneEventPT = offer.TelephoneEvent
	s.mu.Unlock()
}

func (s *sdx7xSession) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("media_session_closed")
	}
	if s.started {
		s.mu.Unlock()
		return nil
	}
	s.started = true
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.mu.Unlock()

	cmd, err := s.buildCommand(runCtx)
	if err != nil {
		s.Close()
		return err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		s.Close()
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		s.Close()
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		s.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		s.Close()
		return fmt.Errorf("sdx7x_bridge_start_failed: %w", err)
	}
	s.mu.Lock()
	s.cmd = cmd
	s.mu.Unlock()

	// Wait for explicit READY line from the native AudioReach/AGM bridge.
	readyCh := make(chan error, 1)
	go func() {
		// Vendor PAL/AGM may emit diagnostics after READY. Keep consuming the
		// pipe so logging cannot stall audio or teardown.
		defer io.Copy(io.Discard, stderr)
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "READY" {
				readyCh <- nil
				return
			}
			if strings.HasPrefix(line, "ERR:") {
				readyCh <- errors.New(strings.TrimPrefix(line, "ERR:"))
				return
			}
			// First-time AudioReach graph setup can take seconds and is
			// invisible otherwise; surface pre-READY chatter in the log.
			log.Printf("sdx7x bridge: %s", line)
		}
		readyCh <- errors.New("sdx7x_bridge_exited_before_ready")
	}()

	select {
	case err := <-readyCh:
		if err != nil {
			s.Close()
			return err
		}
	case <-time.After(20 * time.Second):
		s.Close()
		return errors.New("sdx7x_bridge_ready_timeout")
	case <-runCtx.Done():
		s.Close()
		return runCtx.Err()
	}

	// Start uplink and downlink workers (either RTP or local PCM channels).
	s.wg.Add(2)
	if s.pcmMode {
		go s.runPCMUplink(runCtx, stdin)
		go s.runPCMDownlink(runCtx, stdout)
	} else {
		go s.runUplink(runCtx, stdin)
		go s.runDownlink(runCtx, stdout)
	}
	return nil
}

func (s *sdx7xSession) runPCMUplink(ctx context.Context, stdin io.WriteCloser) {
	defer s.wg.Done()
	defer stdin.Close()
	raw := make([]byte, 320)
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		case frame, ok := <-s.uplink:
			if !ok {
				return
			}
			if len(frame) == 0 {
				continue
			}
			if s.earlyMedia.Load() {
				continue
			}
			if len(frame)*2 > len(raw) {
				raw = make([]byte, len(frame)*2)
			}
			for i, sample := range frame {
				binary.LittleEndian.PutUint16(raw[i*2:], uint16(sample))
			}
			if s.tap != nil {
				s.tap(s.sim, true, frame)
			}
			if _, err := stdin.Write(raw[:len(frame)*2]); err != nil {
				return
			}
		}
	}
}

func (s *sdx7xSession) runPCMDownlink(ctx context.Context, stdout io.ReadCloser) {
	defer s.wg.Done()
	defer close(s.downlink)
	raw := make([]byte, 320)
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		default:
		}
		if _, err := io.ReadFull(stdout, raw); err != nil {
			return
		}
		frame := make([]int16, 160)
		nonzero := false
		for i := 0; i < 160; i++ {
			frame[i] = int16(binary.LittleEndian.Uint16(raw[i*2:]))
			nonzero = nonzero || frame[i] != 0
		}
		if !s.observeDownlinkFrame(nonzero) {
			continue
		}
		if s.tap != nil {
			s.tap(s.sim, false, frame)
		}
		select {
		case s.downlink <- frame:
		default:
		}
	}
}

func (s *sdx7xSession) buildCommand(ctx context.Context) (*exec.Cmd, error) {
	if s.provider.BridgeCommand != nil {
		return s.provider.BridgeCommand(ctx, s.profile, s.sim)
	}
	bridge := s.provider.BridgePath
	if bridge == "" {
		bridge = DefaultSDX7xBridgePath
	}
	args := []string{
		"--slot", strconv.Itoa(s.sim),
		"--play", s.profile.Playback,
		"--cap", s.profile.Capture,
		"--play-rate", strconv.Itoa(s.profile.PlaybackRate),
		"--play-period", strconv.Itoa(s.profile.PlaybackPeriod),
		"--cap-rate", strconv.Itoa(s.profile.CaptureRate),
		"--cap-period", strconv.Itoa(s.profile.CapturePeriod),
	}
	libPath := "/opt/qti-audio/lib:/opt/qti/lib:/usr/lib:/lib"
	var cmd *exec.Cmd
	if _, err := os.Stat("/opt/qti/lib/ld-musl.so.1"); err == nil {
		loaderArgs := append([]string{"--library-path", libPath, bridge}, args...)
		cmd = exec.CommandContext(ctx, "/opt/qti/lib/ld-musl.so.1", loaderArgs...)
	} else {
		cmd = exec.CommandContext(ctx, bridge, args...)
	}
	cmd.Env = []string{
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin",
		"LD_LIBRARY_PATH=" + libPath,
	}
	return cmd, nil
}

func (s *sdx7xSession) runUplink(ctx context.Context, stdin io.WriteCloser) {
	defer s.wg.Done()
	defer stdin.Close()
	pkt := make([]byte, 2048)
	rawPCM := make([]byte, 320) // 160 samples * 2 bytes (20ms @ 8kHz)
	pcm16 := make([]int16, 160)
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		default:
		}
		_ = s.conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, addr, err := s.conn.ReadFromUDP(pkt)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		if n < 12 {
			continue
		}
		s.mu.Lock()
		if !s.remoteLearned && s.peerIP != nil && addr.IP.Equal(s.peerIP) {
			s.remote = addr
			s.remoteLearned = true
		}
		s.mu.Unlock()

		// Only decode PCMU (PT 0) audio payloads.
		pt := pkt[1] & 0x7f
		if pt != 0 {
			continue
		}
		csrc := int(pkt[0] & 0x0f)
		hdrLen := 12 + csrc*4
		if hdrLen >= n {
			continue
		}
		payload := pkt[hdrLen:n]
		if s.earlyMedia.Load() {
			continue
		}
		if len(payload)*2 > len(rawPCM) {
			rawPCM = make([]byte, len(payload)*2)
			pcm16 = make([]int16, len(payload))
		}
		for i, ulaw := range payload {
			sample := ulawToLinear(ulaw)
			pcm16[i] = sample
			binary.LittleEndian.PutUint16(rawPCM[i*2:], uint16(sample))
		}
		if s.tap != nil {
			s.tap(s.sim, true, pcm16[:len(payload)])
		}
		if _, err := stdin.Write(rawPCM[:len(payload)*2]); err != nil {
			return
		}
	}
}

func (s *sdx7xSession) runDownlink(ctx context.Context, stdout io.ReadCloser) {
	defer s.wg.Done()
	raw := make([]byte, 320) // 20ms @ 8kHz, 16-bit mono
	pcm16 := make([]int16, 160)
	rtp := make([]byte, 12+160)
	rtp[0] = 0x80 // V=2
	rtp[1] = 0x00 // PT=0 (PCMU)
	var seq uint16 = 1
	var ts uint32 = 160
	binary.BigEndian.PutUint32(rtp[8:12], 0x53445837) // SSRC "SDX7"

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		default:
		}
		if _, err := io.ReadFull(stdout, raw); err != nil {
			return
		}
		nonzero := false
		for i := 0; i < 160; i++ {
			sample := int16(binary.LittleEndian.Uint16(raw[i*2:]))
			pcm16[i] = sample
			nonzero = nonzero || sample != 0
			rtp[12+i] = linearToUlaw(sample)
		}
		if !s.observeDownlinkFrame(nonzero) {
			continue
		}
		if s.tap != nil {
			s.tap(s.sim, false, pcm16)
		}
		binary.BigEndian.PutUint16(rtp[2:4], seq)
		binary.BigEndian.PutUint32(rtp[4:8], ts)
		seq++
		ts += 160

		s.mu.Lock()
		dst := s.remote
		s.mu.Unlock()
		if dst != nil {
			_, _ = s.conn.WriteToUDP(rtp, dst)
		}
	}
}

func (s *sdx7xSession) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	cancel := s.cancel
	cmd := s.cmd
	close(s.stopCh)
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if s.conn != nil {
		_ = s.conn.Close()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	s.wg.Wait()
	s.provider.release()
}

