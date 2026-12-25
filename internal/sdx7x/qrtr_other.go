//go:build !linux

package sdx7x

import (
	"context"
	"errors"
)

// Transport abstracts the QRTR QMI Voice datagram link so offline tests can
// inject deterministic QMI frames on any host OS.
type Transport interface {
	Send(ctx context.Context, msg QMIMessage) error
	Recv(ctx context.Context) (QMIMessage, error)
	Close() error
}

// DialQRTRVoice is only supported on Linux kernels with AF_QIPCRTR.
func DialQRTRVoice(context.Context) (Transport, error) {
	return nil, errors.New("qrtr_requires_linux")
}
