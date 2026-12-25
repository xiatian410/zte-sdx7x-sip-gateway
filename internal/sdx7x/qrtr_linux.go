//go:build linux

package sdx7x

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	afQIPCRTR          = 42
	qrtrPortCtrl       = 0xfffffffe
	qrtrNodeBcast      = 0xffffffff
	qrtrTypeNewServer  = 4
	qrtrTypeDelServer  = 5
	qrtrTypeNewLookup  = 10
	qrtrCtrlPacketSize = 20
)

type sockaddrQRTR struct {
	Family uint16
	Node   uint32
	Port   uint32
}

// Transport abstracts the QRTR QMI Voice datagram link so offline tests can
// inject deterministic QMI frames without Linux AF_QIPCRTR sockets.
type Transport interface {
	Send(ctx context.Context, msg QMIMessage) error
	Recv(ctx context.Context) (QMIMessage, error)
	Close() error
}

// QRTRTransport communicates directly with Qualcomm QMI Voice (Service 0x09)
// over Linux AF_QIPCRTR without contending on AT serial ports.
type QRTRTransport struct {
	fd   int
	node uint32
	port uint32
	mu   sync.Mutex
}

// DialQRTRVoice discovers QMI Voice (Service 0x09) via the local QRTR name
// service and returns a connected QRTRTransport.
func DialQRTRVoice(ctx context.Context) (*QRTRTransport, error) {
	fd, err := syscall.Socket(afQIPCRTR, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("qrtr_socket_failed: %w", err)
	}
	t := &QRTRTransport{fd: fd}
	if err := t.lookupVoiceService(ctx); err != nil {
		_ = t.Close()
		return nil, err
	}
	return t, nil
}

func (t *QRTRTransport) lookupVoiceService(ctx context.Context) error {
	// Linux AF_QIPCRTR auto-binds each socket to an ephemeral local port on
	// socket() creation; calling bind() with port 0 returns EINVAL.
	var local sockaddrQRTR
	nlen := uint32(unsafe.Sizeof(local))
	_, _, errno := syscall.Syscall(syscall.SYS_GETSOCKNAME, uintptr(t.fd), uintptr(unsafe.Pointer(&local)), uintptr(unsafe.Pointer(&nlen)))
	if errno != 0 {
		return fmt.Errorf("qrtr_getsockname_failed: %w", errno)
	}

	ctrl := sockaddrQRTR{
		Family: afQIPCRTR,
		Node:   local.Node,
		Port:   qrtrPortCtrl,
	}
	pkt := make([]byte, qrtrCtrlPacketSize)
	binary.LittleEndian.PutUint32(pkt[0:4], qrtrTypeNewLookup)
	binary.LittleEndian.PutUint32(pkt[4:8], QMIVoiceServiceID)
	binary.LittleEndian.PutUint32(pkt[8:12], 0) // instance filter 0 (any)

	if err := sendtoQRTR(t.fd, pkt, &ctrl); err != nil {
		return fmt.Errorf("qrtr_lookup_send_failed: %w", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	buf := make([]byte, 4096)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := setRecvTimeout(t.fd, 300*time.Millisecond); err != nil {
			return err
		}
		n, from, err := recvfromQRTR(t.fd, buf)
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
				continue
			}
			return fmt.Errorf("qrtr_lookup_recv_failed: %w", err)
		}
		if from.Port != qrtrPortCtrl || n < qrtrCtrlPacketSize {
			continue
		}
		cmd := binary.LittleEndian.Uint32(buf[0:4])
		svc := binary.LittleEndian.Uint32(buf[4:8])
		node := binary.LittleEndian.Uint32(buf[12:16])
		port := binary.LittleEndian.Uint32(buf[16:20])
		if cmd == qrtrTypeNewServer && svc == QMIVoiceServiceID && node != 0 && port != 0 {
			t.node = node
			t.port = port
			return nil
		}
		if cmd == qrtrTypeNewServer && svc == 0 && node == 0 && port == 0 {
			// End of lookup list without finding Voice service.
			break
		}
	}
	return errors.New("qmi_voice_service_not_found")
}

func (t *QRTRTransport) Send(ctx context.Context, msg QMIMessage) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fd < 0 {
		return errors.New("qrtr_closed")
	}
	dst := sockaddrQRTR{Family: afQIPCRTR, Node: t.node, Port: t.port}
	return sendtoQRTR(t.fd, msg.Encode(), &dst)
}

func (t *QRTRTransport) Recv(ctx context.Context) (QMIMessage, error) {
	buf := make([]byte, 8192)
	for {
		if ctx.Err() != nil {
			return QMIMessage{}, ctx.Err()
		}
		if err := setRecvTimeout(t.fd, 400*time.Millisecond); err != nil {
			return QMIMessage{}, err
		}
		n, from, err := recvfromQRTR(t.fd, buf)
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
				continue
			}
			return QMIMessage{}, err
		}
		if from.Port == qrtrPortCtrl {
			if n >= qrtrCtrlPacketSize {
				cmd := binary.LittleEndian.Uint32(buf[0:4])
				svc := binary.LittleEndian.Uint32(buf[4:8])
				if cmd == qrtrTypeDelServer && svc == QMIVoiceServiceID {
					return QMIMessage{}, errors.New("qmi_voice_service_removed")
				}
			}
			continue
		}
		if from.Node != t.node || from.Port != t.port {
			continue
		}
		return DecodeQMIMessage(buf[:n])
	}
}

func (t *QRTRTransport) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fd < 0 {
		return nil
	}
	fd := t.fd
	t.fd = -1
	return syscall.Close(fd)
}

func setRecvTimeout(fd int, d time.Duration) error {
	tv := syscall.NsecToTimeval(d.Nanoseconds())
	return syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)
}

func sendtoQRTR(fd int, data []byte, dst *sockaddrQRTR) error {
	var ptr uintptr
	if len(data) > 0 {
		ptr = uintptr(unsafe.Pointer(&data[0]))
	}
	_, _, errno := syscall.Syscall6(
		syscall.SYS_SENDTO,
		uintptr(fd),
		ptr,
		uintptr(len(data)),
		0,
		uintptr(unsafe.Pointer(dst)),
		unsafe.Sizeof(*dst),
	)
	if errno != 0 {
		return errno
	}
	return nil
}

func recvfromQRTR(fd int, buf []byte) (int, sockaddrQRTR, error) {
	var from sockaddrQRTR
	fromLen := uint32(unsafe.Sizeof(from))
	n, _, errno := syscall.Syscall6(
		syscall.SYS_RECVFROM,
		uintptr(fd),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		0,
		uintptr(unsafe.Pointer(&from)),
		uintptr(unsafe.Pointer(&fromLen)),
	)
	if errno != 0 {
		return 0, from, errno
	}
	return int(n), from, nil
}
