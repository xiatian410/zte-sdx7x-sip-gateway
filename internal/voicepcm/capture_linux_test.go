//go:build linux && (arm64 || amd64)

package voicepcm

import (
	"bufio"
	"errors"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

func TestCaptureGeometryIsPreparedWithoutStarting(t *testing.T) {
	if iocReadI != 0x80184151 {
		t.Fatal("wrong 64-bit ALSA capture ioctl", iocReadI)
	}
	var operations []uintptr
	c := &VoiceCapture{control: func(req uintptr, arg unsafe.Pointer) error {
		operations = append(operations, req)
		if req == iocHwParams {
			hw := (*sndPcmHwParams)(arg)
			if hw.Intervals[paramRate].Min != 8000 || hw.Intervals[paramBufferSize].Min != 1920 || hw.Intervals[paramPeriodSize].Min != 960 {
				t.Fatal("capture did not use stock geometry")
			}
		}
		return nil
	}}
	if err := c.configure(); err != nil {
		t.Fatal(err)
	}
	if len(operations) != 3 || operations[2] != iocPrepare || c.started {
		t.Fatal("capture started before parent applied DSP state", operations)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil || len(operations) != 4 || operations[3] != iocStart {
		t.Fatal("duplicate START changed PCM", err, operations)
	}
}

func TestCaptureRejectsRefinedGeometryInsteadOfMisinterpretingAudio(t *testing.T) {
	c := &VoiceCapture{control: func(req uintptr, arg unsafe.Pointer) error {
		if req != iocHwParams {
			t.Fatal("unexpected operation after bad geometry")
		}
		(*sndPcmHwParams)(arg).Intervals[paramRate].Min = 16000
		return nil
	}}
	if err := c.configure(); err == nil {
		t.Fatal("8k stream accepted a 16k readback")
	}
}

func TestCaptureReadHonorsTransferCountAndNegativeResult(t *testing.T) {
	for _, value := range []int64{2, 0, 161, -int64(syscall.EBADF)} {
		c := &VoiceCapture{started: true, control: func(req uintptr, arg unsafe.Pointer) error {
			if req != iocReadI {
				t.Fatal("unexpected ioctl")
			}
			x := (*sndXferi)(arg)
			if x.Frames != 160 || x.Buf == 0 {
				t.Fatal("bad read request")
			}
			x.Result = value
			return nil
		}}
		n, err := c.Read(make([]int16, 160))
		if value == 2 {
			if n != 2 || err != nil {
				t.Fatal("partial transfer mishandled", n, err)
			}
		} else if err == nil || n != 0 {
			t.Fatal("unread tail was accepted as PCM", value, n, err)
		}
	}
}

func TestCaptureRecoversXRunWithoutReturningUnfilledSamples(t *testing.T) {
	var ops []uintptr
	reads := 0
	c := &VoiceCapture{started: true, control: func(req uintptr, arg unsafe.Pointer) error {
		ops = append(ops, req)
		if req == iocReadI {
			reads++
			if reads == 1 {
				return syscall.EPIPE
			}
			(*sndXferi)(arg).Result = 160
		}
		return nil
	}}
	if n, err := c.Read(make([]int16, 160)); err != nil || n != 160 {
		t.Fatal(n, err)
	}
	if len(ops) != 5 || ops[1] != iocDrop || ops[2] != iocPrepare || ops[3] != iocStart {
		t.Fatal("bad xrun recovery", ops)
	}
	c.control = func(uintptr, unsafe.Pointer) error { return syscall.EIO }
	if n, err := c.Read(make([]int16, 160)); n != 0 || !errors.Is(err, syscall.EIO) {
		t.Fatal("failed recovery invented PCM", n, err)
	}
}

func TestCaptureTimeoutRecoveryDropsRunningStreamBeforePrepare(t *testing.T) {
	state := "running"
	reads := 0
	c := &VoiceCapture{started: true, control: func(req uintptr, arg unsafe.Pointer) error {
		switch req {
		case iocReadI:
			reads++
			if reads == 1 {
				return syscall.EIO
			}
			(*sndXferi)(arg).Result = 160
		case iocDrop:
			state = "setup"
		case iocPrepare:
			if state == "running" {
				return syscall.EBUSY
			}
			state = "prepared"
		case iocStart:
			if state != "prepared" {
				return syscall.EBADFD
			}
			state = "running"
		}
		return nil
	}}
	if n, err := c.Read(make([]int16, 160)); err != nil || n != 160 || !c.started {
		t.Fatal(n, err, state)
	}
}

func TestCaptureEndpointUsesNameAndDirection(t *testing.T) {
	for _, test := range []struct{ table, want string }{
		{"00-09: FE_ST_VOICE_C (*) :  : capture 1\n", "/dev/snd/pcmC0D9c"},
		{"02-54: FE_ST_VOICE_C (*) :  : capture 1\n", "/dev/snd/pcmC2D54c"},
		{"00-09: FE_ST_VOICE_C_OTHER (*) :  : capture 1\n", ""},
		{"00-09: FE_ST_VOICE_C (*) :  : playback 1\n", ""},
		{"00-09: FE_ST_VOICE_C (*) :  : capture 1\n01-09: FE_ST_VOICE_C (*) :  : capture 1\n", ""},
	} {
		got, err := parsePCMScanner(bufio.NewScanner(strings.NewReader(test.table)), "FE_ST_VOICE_C", "capture", "c")
		if got != test.want || (err != nil) != (test.want == "") {
			t.Fatal(got, err, test)
		}
	}
}
