//go:build !linux

package sdx7x

import (
	"context"
	"errors"
)

func VoiceNVIO(context.Context, VoiceNVRequest) (VoiceNVResult, error) {
	return VoiceNVResult{Error: "nv_unsupported_os"}, errors.New("nv_unsupported_os")
}
