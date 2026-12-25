//go:build linux

package media

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestSDX7xProviderRejectsUnvalidatedProfileByDefault(t *testing.T) {
	dir := t.TempDir()
	prof := SDX7xProfile("topflow")
	raw, _ := json.Marshal(prof)
	profPath := filepath.Join(dir, "media.json")
	boardPath := filepath.Join(dir, "compatible")
	_ = os.WriteFile(profPath, raw, 0644)
	_ = os.WriteFile(boardPath, []byte("zte,mu5252\x00qcom,sdx75\x00"), 0644)

	p := &SDX7xProvider{
		ProfilePath: profPath,
		BoardPath:   boardPath,
		BridgeCommand: func(ctx context.Context, _ Profile, _ int) (*exec.Cmd, error) {
			return exec.CommandContext(ctx, "true"), nil
		},
	}
	if err := p.Ready(); err == nil || err.Error() != "media_profile_not_validated" {
		t.Fatalf("expected media_profile_not_validated, got %v", err)
	}

	p.AllowUnvalidated = true
	if err := p.Ready(); err != nil {
		t.Fatalf("expected ready with AllowUnvalidated, got %v", err)
	}
}

func TestSDX7xSessionBidirectionalRTPLoopbackAndTap(t *testing.T) {
	dir := t.TempDir()
	prof := SDX7xProfile("topflow")
	prof.Validated = true
	raw, _ := json.Marshal(prof)
	profPath := filepath.Join(dir, "media.json")
	boardPath := filepath.Join(dir, "compatible")
	_ = os.WriteFile(profPath, raw, 0644)
	_ = os.WriteFile(boardPath, []byte("zte,mu5252\x00qcom,sdx75\x00"), 0644)

	// Fake bridge: emits READY on stderr, echoes stdin PCM straight to stdout.
	script := filepath.Join(dir, "fake-bridge.sh")
	_ = os.WriteFile(script, []byte("#!/bin/sh\necho READY >&2\nexec cat\n"), 0755)

	var uplinkHits, downlinkHits atomic.Int32
	p := &SDX7xProvider{
		ProfilePath: profPath,
		BoardPath:   boardPath,
		Listen:      "127.0.0.1:0",
		Tap: func(slot int, uplink bool, pcm []int16) {
			if len(pcm) == 160 {
				if uplink {
					uplinkHits.Add(1)
				} else {
					downlinkHits.Add(1)
				}
			}
		},
		BridgeCommand: func(ctx context.Context, _ Profile, _ int) (*exec.Cmd, error) {
			return exec.CommandContext(ctx, script), nil
		},
	}

	peerConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer peerConn.Close()
	peerAddr := peerConn.LocalAddr().(*net.UDPAddr)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := p.Reserve(ctx, 0, peerAddr.IP)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	defer stream.Close()
	stream.SetPeer(Offer{Address: peerAddr, TelephoneEvent: -1})
	if err := stream.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Send one 20ms PCMU RTP packet to the gateway session.
	gwAddr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: stream.Port()}
	rtp := make([]byte, 12+160)
	rtp[0] = 0x80
	rtp[1] = 0x00
	binary.BigEndian.PutUint16(rtp[2:4], 1)
	binary.BigEndian.PutUint32(rtp[4:8], 160)
	for i := 0; i < 160; i++ {
		rtp[12+i] = linearToUlaw(int16((i % 8) * 1000))
	}
	if _, err := peerConn.WriteToUDP(rtp, gwAddr); err != nil {
		t.Fatal(err)
	}

	// Expect echoed RTP packet back on peerConn.
	buf := make([]byte, 512)
	_ = peerConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := peerConn.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("expected echoed RTP packet, got err=%v", err)
	}
	if n != 12+160 || buf[1]&0x7f != 0 {
		t.Fatalf("unexpected RTP packet len=%d pt=%d", n, buf[1]&0x7f)
	}
	if uplinkHits.Load() < 1 || downlinkHits.Load() < 1 {
		t.Fatalf("expected tap hits on both directions, got ul=%d dl=%d", uplinkHits.Load(), downlinkHits.Load())
	}
}

func TestSDX7xProviderReservePCMLoopbackWithVendorLogBurst(t *testing.T) {
	dir := t.TempDir()
	prof := SDX7xProfile("topflow")
	prof.Validated = true
	raw, _ := json.Marshal(prof)
	profPath := filepath.Join(dir, "media.json")
	boardPath := filepath.Join(dir, "compatible")
	_ = os.WriteFile(profPath, raw, 0644)
	_ = os.WriteFile(boardPath, []byte("zte,mu5252\x00qcom,sdx75\x00"), 0644)

	script := filepath.Join(dir, "fake-bridge.sh")
	_ = os.WriteFile(script, []byte("#!/bin/sh\necho READY >&2\ndd if=/dev/zero bs=65536 count=4 >&2 2>/dev/null\nexec cat\n"), 0755)

	var p PCMProvider = &SDX7xProvider{
		ProfilePath: profPath,
		BoardPath:   boardPath,
		BridgeCommand: func(ctx context.Context, _ Profile, _ int) (*exec.Cmd, error) {
			return exec.CommandContext(ctx, script), nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := p.ReservePCM(ctx, 0)
	if err != nil {
		t.Fatalf("ReservePCM: %v", err)
	}
	defer stream.Close()
	if err := stream.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	in := make([]int16, 160)
	for i := range in {
		in[i] = int16(i * 10)
	}
	stream.Uplink() <- in
	select {
	case out := <-stream.Downlink():
		if len(out) != 160 || out[15] != 150 {
			t.Fatalf("unexpected PCM loopback frame: len=%d sample15=%d", len(out), out[15])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for PCM downlink frame")
	}
}

func TestSDX7xRecordingReadyWithoutVBRoute(t *testing.T) {
	dir := t.TempDir()
	profPath := filepath.Join(dir, "media.json")
	boardPath := filepath.Join(dir, "compatible")
	modelPath := filepath.Join(dir, "model")
	_ = os.WriteFile(boardPath, []byte("zte,mu5252\x00qcom,sdx75\x00"), 0644)
	_ = os.WriteFile(modelPath, []byte("topflow"), 0644)
	pcmPath := filepath.Join(dir, "pcm")
	_ = os.WriteFile(pcmPath, []byte("100-00: VOICEMMODE1p : VOICEMMODE1p : playback 1\n100-01: VOICEMMODE1c : VOICEMMODE1c : capture 1\n00-00: FE_ST_VOICE_PCM_P : : playback 1\n00-01: FE_ST_VOICE_C : : capture 1\n"), 0644)
	sdxProf := SDX7xProfile("topflow")
	raw, _ := json.Marshal(sdxProf)
	_ = os.WriteFile(profPath, raw, 0644)
	a := &ALSA{
		ProfilePath:      profPath,
		BoardPath:        boardPath,
		ModelPath:        modelPath,
		PCMPath:          pcmPath,
		SDX7x:            true,
		AllowUnvalidated: true,
		SDX7xReady:       func() error { return nil },
	}
	if err := a.RecordingReady(); err != nil {
		t.Fatalf("sdx7x downlink capture must not require the UNISOC VBC route: %v", err)
	}
	e5Prof := Profile{
		Version: 1, Validated: true, Evidence: "fixture", Compatible: "zte,mu5252", Model: "topflow",
		Playback: "FE_ST_VOICE_PCM_P", Capture: "FE_ST_VOICE_C",
		PlaybackRate: 16000, CaptureRate: 8000, PlaybackPeriod: 640, CapturePeriod: 960,
		Routes: []Route{
			{Name: "VBC_DSP_VOICE_PCM_PLAY_MODE", Value: "VOICE_PCM_PLAY_UPLINK_ONLY"},
			{Name: "VBC_DSP_VOICE_CAPTURE_TYPE", Value: "VOICE_CAPTURE_UPLINK_WITHOUT_INCALLMUSIC_DOWNLINK"},
		},
	}
	raw, _ = json.Marshal(e5Prof)
	_ = os.WriteFile(profPath, raw, 0644)
	other := &ALSA{ProfilePath: profPath, BoardPath: boardPath, ModelPath: modelPath, PCMPath: pcmPath, AllowUnvalidated: true}
	if err := other.RecordingReady(); err == nil || err.Error() != "voicemail_requires_downlink_capture" {
		t.Fatalf("other backends still require the downlink route, got %v", err)
	}
}

func TestSDX7xProviderRecordingReady(t *testing.T) {
	dir := t.TempDir()
	prof := SDX7xProfile("topflow")
	raw, _ := json.Marshal(prof)
	profPath := filepath.Join(dir, "media.json")
	boardPath := filepath.Join(dir, "compatible")
	_ = os.WriteFile(profPath, raw, 0644)
	_ = os.WriteFile(boardPath, []byte("zte,mu5252\x00qcom,sdx75\x00"), 0644)
	p := &SDX7xProvider{
		ProfilePath:      profPath,
		BoardPath:        boardPath,
		AllowUnvalidated: true,
		BridgeCommand: func(ctx context.Context, _ Profile, _ int) (*exec.Cmd, error) {
			return exec.CommandContext(ctx, "true"), nil
		},
	}
	// The mailbox/voicemail manager asserts this exact interface.
	var recorder interface{ RecordingReady() error } = p
	if err := recorder.RecordingReady(); err != nil {
		t.Fatalf("sdx7x provider must expose the bridge downlink capture: %v", err)
	}
}
