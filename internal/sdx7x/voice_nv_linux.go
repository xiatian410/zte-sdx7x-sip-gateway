//go:build linux

package sdx7x

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
)

type diagVoiceNVIO struct {
	fd         int
	node, port uint32
}

func (d diagVoiceNVIO) Read(ctx context.Context, id string) (VoiceNVValue, error) {
	if err := ctx.Err(); err != nil {
		return VoiceNVValue{}, err
	}
	if _, ok := VoiceNVTargets[id]; !ok {
		return VoiceNVValue{}, errors.New("invalid_nv_scope")
	}
	if id == VoiceNVLegacyID {
		raw, status, err := diagReadLegacyNV(d.fd, d.node, d.port, nvDisableCMCallTypeID)
		if err != nil {
			return VoiceNVValue{}, err
		}
		// Inactive 5280 already has the effective zero mask and needs no write.
		if status == 5 {
			return VoiceNVValue{Present: true, Value: "0000000000000000"}, nil
		}
		if status != 0 || len(raw) < 8 {
			return VoiceNVValue{}, errors.New("nv_read_status")
		}
		return VoiceNVValue{Present: true, Value: hex.EncodeToString(raw[:8])}, nil
	}
	fd, eno, err := efsOpen(d.fd, d.node, d.port, id, 0, 0)
	if err != nil {
		return VoiceNVValue{}, err
	}
	if eno == 2 {
		return VoiceNVValue{}, nil
	}
	if eno != 0 || fd < 0 {
		return VoiceNVValue{}, fmt.Errorf("efs_open_errno_%d", eno)
	}
	raw, eno, err := efsRead(d.fd, d.node, d.port, fd)
	efsClose(d.fd, d.node, d.port, fd)
	if err != nil {
		return VoiceNVValue{}, err
	}
	if eno != 0 || len(raw) > 64 {
		return VoiceNVValue{}, errors.New("invalid_nv_value")
	}
	return VoiceNVValue{Present: true, Value: hex.EncodeToString(raw)}, nil
}

func (d diagVoiceNVIO) Write(ctx context.Context, id string, expected, next VoiceNVValue) error {
	if !validVoiceNVCurrent(id, expected) || !validVoiceNVValue(id, next) {
		return errors.New("invalid_nv_scope")
	}
	current, err := d.Read(ctx, id)
	if err != nil {
		return err
	}
	if current != expected {
		return errors.New("nv_conflict")
	}
	if id == VoiceNVLegacyID {
		raw, status, err := diagReadLegacyNV(d.fd, d.node, d.port, nvDisableCMCallTypeID)
		if err != nil || status != 0 || len(raw) != 128 {
			return errors.New("nv_read_status")
		}
		if hex.EncodeToString(raw[:8]) != expected.Value {
			return errors.New("nv_conflict")
		}
		// Preserve every byte outside the item's documented 8-byte value.
		payload, err := replaceLegacyVoicePrefix(raw, next.Value)
		if err != nil {
			return err
		}
		status, err = diagWriteLegacyNV(d.fd, d.node, d.port, nvDisableCMCallTypeID, payload)
		if err != nil {
			return err
		}
		if status != 0 {
			return errors.New("nv_write_status")
		}
		return nil
	}
	if !next.Present {
		req := append([]byte{0x4b, 0x13, 8, 0}, append([]byte(id), 0)...)
		resp, err := diagRPC(d.fd, d.node, d.port, req)
		if err != nil {
			return err
		}
		if len(resp) < 8 || resp[0] != 0x4b || resp[1] != 0x13 || binary.LittleEndian.Uint16(resp[2:4]) != 8 || binary.LittleEndian.Uint32(resp[4:8]) != 0 {
			return errors.New("efs_unlink_failed")
		}
		return nil
	}
	fd, eno, err := efsOpen(d.fd, d.node, d.port, id, 0x241, 0600)
	if err != nil {
		return err
	}
	if eno != 0 || fd < 0 {
		return fmt.Errorf("efs_write_open_errno_%d", eno)
	}
	value, _ := hex.DecodeString(next.Value)
	eno, err = efsWrite(d.fd, d.node, d.port, fd, value)
	efsClose(d.fd, d.node, d.port, fd)
	if err != nil {
		return err
	}
	if eno != 0 {
		return fmt.Errorf("efs_write_errno_%d", eno)
	}
	return nil
}
func (d diagVoiceNVIO) Sync(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return efsSyncNoWait(d.fd, d.node, d.port)
}

// voiceNVBoard matches the boards platform.go routes to the sdx7x backend.
func voiceNVBoard(compatible []byte) bool {
	for _, value := range strings.Split(string(compatible), "\x00") {
		if value == "zte,mu5252" || value == "zte,mu5250" {
			return true
		}
	}
	return false
}

func VoiceNVIO(ctx context.Context, req VoiceNVRequest) (VoiceNVResult, error) {
	fail := func(code string) (VoiceNVResult, error) { return VoiceNVResult{Error: code}, errors.New(code) }
	compatible, err := os.ReadFile("/proc/device-tree/compatible")
	if err != nil || !voiceNVBoard(compatible) {
		return fail("nv_board_mismatch")
	}
	serial, err := os.ReadFile("/sys/devices/soc0/serial_number")
	if err != nil || len(strings.TrimSpace(string(serial))) == 0 {
		return fail("nv_device_identity_unavailable")
	}
	lock, err := os.OpenFile("/run/e5-sip/nv-io.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fail("nv_lock_failed")
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return fail("nv_busy")
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	node, port, err := lookupDiagModemCmd(ctx)
	if err != nil {
		return fail("nv_diag_unavailable")
	}
	fd, err := syscall.Socket(afQIPCRTR, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return fail("nv_diag_unavailable")
	}
	defer syscall.Close(fd)
	out, err := executeVoiceNV(ctx, req, diagVoiceNVIO{fd, node, port})
	sum := sha256.Sum256(serial)
	out.DeviceID = hex.EncodeToString(sum[:])
	return out, err
}
