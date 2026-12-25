//go:build linux

package sdx7x

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"syscall"
	"time"
	"unsafe"
)

const (
	qmiDiagServiceID      uint32 = 4097 // 0x1001 DIAG service
	qmiDiagModemCmdInst   uint32 = 1    // MODEM:CMD instance
	nvDisableCMCallTypeID uint16 = 5280 // NV_DISABLE_CM_CALL_TYPE_I
	diagCmdNVRead         byte   = 0x26
	diagCmdNVWrite        byte   = 0x27
)

// VoiceEFSItem represents one modem EFS NV item controlling VoLTE/VoNR voice.
type VoiceEFSItem struct {
	Path    string `json:"path"`
	Current string `json:"current"`
	Desired string `json:"desired"`
	OK      bool   `json:"ok"`
	Changed bool   `json:"changed,omitempty"`
	Error   string `json:"error,omitempty"`
}

// VoiceEFSReport summarizes live modem EFS voice settings on SDX7x.
type VoiceEFSReport struct {
	DiagNode       uint32         `json:"diag_node"`
	DiagPort       uint32         `json:"diag_port"`
	Unlocked       bool           `json:"unlocked"`
	Synced         bool           `json:"synced,omitempty"`
	SavedSnapshot  bool           `json:"saved_snapshot,omitempty"`
	RebootRequired bool           `json:"reboot_required,omitempty"`
	Items          []VoiceEFSItem `json:"items"`
}

func lookupDiagModemCmd(ctx context.Context) (uint32, uint32, error) {
	fd, err := syscall.Socket(afQIPCRTR, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return 0, 0, fmt.Errorf("qrtr_socket_failed: %w", err)
	}
	defer syscall.Close(fd)

	var local sockaddrQRTR
	nlen := uint32(unsafe.Sizeof(local))
	_, _, errno := syscall.Syscall(syscall.SYS_GETSOCKNAME, uintptr(fd), uintptr(unsafe.Pointer(&local)), uintptr(unsafe.Pointer(&nlen)))
	if errno != 0 {
		return 0, 0, fmt.Errorf("qrtr_getsockname_failed: %w", errno)
	}
	ctrl := sockaddrQRTR{Family: afQIPCRTR, Node: local.Node, Port: qrtrPortCtrl}
	pkt := make([]byte, qrtrCtrlPacketSize)
	binary.LittleEndian.PutUint32(pkt[0:4], qrtrTypeNewLookup)
	binary.LittleEndian.PutUint32(pkt[4:8], qmiDiagServiceID)
	binary.LittleEndian.PutUint32(pkt[8:12], qmiDiagModemCmdInst)
	if err := sendtoQRTR(fd, pkt, &ctrl); err != nil {
		return 0, 0, fmt.Errorf("diag_lookup_send_failed: %w", err)
	}
	deadline := time.Now().Add(4 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	buf := make([]byte, 256)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return 0, 0, ctx.Err()
		}
		tv := syscall.Timeval{Sec: 0, Usec: 250000}
		_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)
		n, _, err := recvfromQRTR(fd, buf)
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
				continue
			}
			return 0, 0, err
		}
		if n < 20 {
			continue
		}
		if binary.LittleEndian.Uint32(buf[0:4]) != qrtrTypeNewServer {
			continue
		}
		svc := binary.LittleEndian.Uint32(buf[4:8])
		// DIAG uses an unversioned raw instance (MODEM:CMD = 1), unlike QMI.
		inst := binary.LittleEndian.Uint32(buf[8:12])
		node := binary.LittleEndian.Uint32(buf[12:16])
		port := binary.LittleEndian.Uint32(buf[16:20])
		if svc == qmiDiagServiceID && inst == qmiDiagModemCmdInst && (node != 0 || port != 0) {
			return node, port, nil
		}
	}
	return 0, 0, errors.New("diag_modem_cmd_not_found")
}

func diagRPC(fd int, node, port uint32, req []byte) ([]byte, error) {
	sa := sockaddrQRTR{Family: afQIPCRTR, Node: node, Port: port}
	if err := sendtoQRTR(fd, req, &sa); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_ = setRecvTimeout(fd, 250*time.Millisecond)
		rx := make([]byte, 4096)
		n, from, err := recvfromQRTR(fd, rx)
		if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if from.Node != node || from.Port != port {
			continue
		}
		rx = rx[:n]
		if n >= 4 && rx[0] == 0x7e && rx[1] == 1 {
			size := int(binary.LittleEndian.Uint16(rx[2:4]))
			if 4+size > n {
				return nil, errors.New("diag_truncated_response")
			}
			rx = rx[4 : 4+size]
		}
		if len(rx) == 0 || rx[0] != req[0] {
			continue
		}
		if req[0] == 0x4b && (len(rx) < 4 || len(req) < 4 || rx[1] != req[1] || binary.LittleEndian.Uint16(rx[2:4]) != binary.LittleEndian.Uint16(req[2:4])) {
			continue
		}
		if (req[0] == 0x26 || req[0] == 0x27) && (len(rx) < 3 || binary.LittleEndian.Uint16(rx[1:3]) != binary.LittleEndian.Uint16(req[1:3])) {
			continue
		}
		return rx, nil
	}
	return nil, errors.New("diag_response_deadline")
}

func efsOpen(fd int, node, port uint32, path string, oflag, mode uint32) (int32, uint32, error) {
	p := append([]byte(path), 0)
	req := make([]byte, 12+len(p))
	req[0], req[1] = 0x4B, 0x13
	binary.LittleEndian.PutUint16(req[2:4], 0x0002)
	binary.LittleEndian.PutUint32(req[4:8], oflag)
	binary.LittleEndian.PutUint32(req[8:12], mode)
	copy(req[12:], p)
	resp, err := diagRPC(fd, node, port, req)
	if err != nil {
		return -1, 0, err
	}
	if len(resp) < 12 || resp[0] != 0x4B || resp[1] != 0x13 {
		return -1, 0, fmt.Errorf("efs_open_bad_resp:%s", hex.EncodeToString(resp))
	}
	return int32(binary.LittleEndian.Uint32(resp[4:8])), binary.LittleEndian.Uint32(resp[8:12]), nil
}

func efsRead(fd int, node, port uint32, efd int32) ([]byte, uint32, error) {
	req := make([]byte, 16)
	req[0], req[1] = 0x4B, 0x13
	binary.LittleEndian.PutUint16(req[2:4], 0x0004)
	binary.LittleEndian.PutUint32(req[4:8], uint32(efd))
	binary.LittleEndian.PutUint32(req[8:12], 64)
	binary.LittleEndian.PutUint32(req[12:16], 0)
	resp, err := diagRPC(fd, node, port, req)
	if err != nil {
		return nil, 0, err
	}
	if len(resp) < 20 || resp[0] != 0x4B || resp[1] != 0x13 {
		return nil, 0, fmt.Errorf("efs_read_bad_resp:%s", hex.EncodeToString(resp))
	}
	nread := int32(binary.LittleEndian.Uint32(resp[12:16]))
	eno := binary.LittleEndian.Uint32(resp[16:20])
	if eno != 0 || nread < 0 {
		return nil, eno, nil
	}
	if 20+int(nread) > len(resp) {
		return nil, 0, errors.New("efs_read_truncated_response")
	}
	return resp[20 : 20+nread], 0, nil
}

func efsWrite(fd int, node, port uint32, efd int32, val []byte) (uint32, error) {
	req := make([]byte, 12+len(val))
	req[0], req[1] = 0x4B, 0x13
	binary.LittleEndian.PutUint16(req[2:4], 0x0005)
	binary.LittleEndian.PutUint32(req[4:8], uint32(efd))
	binary.LittleEndian.PutUint32(req[8:12], 0)
	copy(req[12:], val)
	resp, err := diagRPC(fd, node, port, req)
	if err != nil {
		return 0, err
	}
	if len(resp) < 20 || resp[0] != 0x4B || resp[1] != 0x13 {
		return 0, fmt.Errorf("efs_write_bad_resp:%s", hex.EncodeToString(resp))
	}
	return binary.LittleEndian.Uint32(resp[16:20]), nil
}

func efsClose(fd int, node, port uint32, efd int32) {
	req := make([]byte, 8)
	req[0], req[1] = 0x4B, 0x13
	binary.LittleEndian.PutUint16(req[2:4], 0x0003)
	binary.LittleEndian.PutUint32(req[4:8], uint32(efd))
	_, _ = diagRPC(fd, node, port, req)
}

func efsSyncNoWait(fd int, node, port uint32) error {
	p := append([]byte("/"), 0)
	req := make([]byte, 6+len(p))
	req[0], req[1] = 0x4B, 0x13
	binary.LittleEndian.PutUint16(req[2:4], 0x0030)
	binary.LittleEndian.PutUint16(req[4:6], 1)
	copy(req[6:], p)
	resp, err := diagRPC(fd, node, port, req)
	if err != nil {
		return err
	}
	if len(resp) < 14 || resp[0] != 0x4B || resp[1] != 0x13 {
		return fmt.Errorf("efs_sync_bad_resp:%s", hex.EncodeToString(resp))
	}
	if eno := binary.LittleEndian.Uint32(resp[10:14]); eno != 0 {
		return fmt.Errorf("efs_sync_errno_%d", eno)
	}
	return nil
}

func diagReadLegacyNV(fd int, node, port uint32, item uint16) ([]byte, uint16, error) {
	req := make([]byte, 133)
	req[0] = diagCmdNVRead
	binary.LittleEndian.PutUint16(req[1:3], item)
	resp, err := diagRPC(fd, node, port, req)
	if err != nil {
		return nil, 0, err
	}
	if len(resp) < 133 || resp[0] != diagCmdNVRead {
		return nil, 0, fmt.Errorf("nv_read_bad_resp:%s", hex.EncodeToString(resp))
	}
	return resp[3:131], binary.LittleEndian.Uint16(resp[131:133]), nil
}

func diagWriteLegacyNV(fd int, node, port uint32, item uint16, data []byte) (uint16, error) {
	req := make([]byte, 133)
	req[0] = diagCmdNVWrite
	binary.LittleEndian.PutUint16(req[1:3], item)
	copy(req[3:131], data)
	resp, err := diagRPC(fd, node, port, req)
	if err != nil {
		return 0, err
	}
	if len(resp) < 133 || resp[0] != diagCmdNVWrite {
		return 0, fmt.Errorf("nv_write_bad_resp:%s", hex.EncodeToString(resp))
	}
	return binary.LittleEndian.Uint16(resp[131:133]), nil
}

// ManageVoiceEFS is a read-only compatibility report. Journaled ucode owns writes.
func ManageVoiceEFS(ctx context.Context, apply, saveSnapshot bool) (VoiceEFSReport, error) {
	if apply || saveSnapshot {
		return VoiceEFSReport{}, errors.New("use_voice_nv_controller")
	}
	state, err := VoiceNVIO(ctx, VoiceNVRequest{Action: "read"})
	if err != nil {
		return VoiceEFSReport{}, err
	}
	rep := VoiceEFSReport{Unlocked: true, Items: []VoiceEFSItem{}}
	for id, want := range VoiceNVTargets {
		got := state.Items[id]
		item := VoiceEFSItem{Path: id, Current: got.Value, Desired: want, OK: got.Present && got.Value == want}
		if !got.Present {
			item.Error = "open_errno_2"
		}
		if !item.OK {
			rep.Unlocked = false
		}
		rep.Items = append(rep.Items, item)
	}
	return rep, nil
}

// Whole-snapshot clearing is intentionally unavailable: restoration is item-scoped.
func RevertVoiceEFSSnapshot(context.Context) error { return errors.New("use_voice_nv_controller") }
