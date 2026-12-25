//go:build !linux

package sdx7x

import (
	"context"
	"errors"
)

type VoiceEFSItem struct {
	Path    string `json:"path"`
	Current string `json:"current"`
	Desired string `json:"desired"`
	OK      bool   `json:"ok"`
	Changed bool   `json:"changed,omitempty"`
	Error   string `json:"error,omitempty"`
}

type VoiceEFSReport struct {
	DiagNode       uint32         `json:"diag_node"`
	DiagPort       uint32         `json:"diag_port"`
	Unlocked       bool           `json:"unlocked"`
	Synced         bool           `json:"synced,omitempty"`
	SavedSnapshot  bool           `json:"saved_snapshot,omitempty"`
	RebootRequired bool           `json:"reboot_required,omitempty"`
	Items          []VoiceEFSItem `json:"items"`
}

func ManageVoiceEFS(ctx context.Context, apply, saveSnapshot bool) (VoiceEFSReport, error) {
	return VoiceEFSReport{}, errors.New("sdx7x_efs_unlock_unsupported_os")
}

func RevertVoiceEFSSnapshot(ctx context.Context) error {
	return errors.New("sdx7x_efs_unlock_unsupported_os")
}
