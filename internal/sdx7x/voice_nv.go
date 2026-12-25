package sdx7x

import (
	"context"
	"encoding/hex"
	"errors"
)

const VoiceNVLegacyID = "nv:5280"

var VoiceNVTargets = map[string]string{
	VoiceNVLegacyID:                                      "0000000000000000",
	"/nv/item_files/modem/mmode/sms_only":                "00",
	"/nv/item_files/modem/mmode/ue_usage_setting":        "00",
	"/nv/item_files/modem/mmode/voice_domain_pref":       "03",
	"/nv/item_files/modem/mmode/nr5g_full_voice_support": "01",
	"/nv/item_files/ims/IMS_enable":                      "01",
}

type VoiceNVValue struct {
	Present bool   `json:"present"`
	Value   string `json:"value"`
}
type VoiceNVWrite struct {
	ID       string       `json:"id"`
	Expected VoiceNVValue `json:"expected"`
	Next     VoiceNVValue `json:"next"`
}
type VoiceNVRequest struct {
	Action string         `json:"action"`
	Writes []VoiceNVWrite `json:"writes,omitempty"`
}
type VoiceNVResult struct {
	OK       bool                    `json:"ok"`
	DeviceID string                  `json:"device_id,omitempty"`
	Items    map[string]VoiceNVValue `json:"items,omitempty"`
	Changed  []string                `json:"changed,omitempty"`
	Error    string                  `json:"error,omitempty"`
}

// The native layer is limited to scoped compare/write/readback primitives.
// Ownership, original-value journals, user intent and force decisions live in ucode.
type voiceNVIO interface {
	Read(context.Context, string) (VoiceNVValue, error)
	Write(context.Context, string, VoiceNVValue, VoiceNVValue) error
	Sync(context.Context) error
}

func validVoiceNVValue(id string, v VoiceNVValue) bool {
	if _, ok := VoiceNVTargets[id]; !ok {
		return false
	}
	if !v.Present {
		return id != VoiceNVLegacyID && v.Value == ""
	}
	raw, err := hex.DecodeString(v.Value)
	size := 1
	if id == VoiceNVLegacyID {
		size = 8
	}
	return err == nil && len(raw) == size
}

func validVoiceNVCurrent(id string, v VoiceNVValue) bool {
	if _, ok := VoiceNVTargets[id]; !ok {
		return false
	}
	if id == VoiceNVLegacyID || !v.Present {
		return validVoiceNVValue(id, v)
	}
	raw, err := hex.DecodeString(v.Value)
	return err == nil && len(raw) <= 64
}

func executeVoiceNV(ctx context.Context, req VoiceNVRequest, io voiceNVIO) (VoiceNVResult, error) {
	out := VoiceNVResult{Items: map[string]VoiceNVValue{}, Changed: []string{}}
	fail := func(code string, err error) (VoiceNVResult, error) { out.Error = code; return out, err }
	if req.Action != "read" && req.Action != "apply" && req.Action != "sync" {
		return fail("invalid_nv_action", errors.New("invalid_nv_action"))
	}
	if req.Action != "apply" && len(req.Writes) != 0 {
		return fail("invalid_nv_request", errors.New("invalid_nv_request"))
	}
	if len(req.Writes) > len(VoiceNVTargets) {
		return fail("invalid_nv_scope", errors.New("invalid_nv_scope"))
	}
	seen := map[string]bool{}
	for _, w := range req.Writes {
		if seen[w.ID] || !validVoiceNVCurrent(w.ID, w.Expected) || !validVoiceNVValue(w.ID, w.Next) {
			return fail("invalid_nv_scope", errors.New("invalid_nv_scope"))
		}
		seen[w.ID] = true
	}
	if req.Action == "read" {
		for id := range VoiceNVTargets {
			if err := ctx.Err(); err != nil {
				return fail("nv_read_failed", err)
			}
			value, err := io.Read(ctx, id)
			if err != nil {
				return fail("nv_read_failed", err)
			}
			if !validVoiceNVCurrent(id, value) {
				return fail("invalid_nv_value", errors.New("invalid_nv_value"))
			}
			out.Items[id] = value
		}
	} else if req.Action == "apply" {
		// Preflight the entire batch before the first write. Force never bypasses
		// this primitive: ucode must supply exactly the previewed current values.
		for _, w := range req.Writes {
			value, err := io.Read(ctx, w.ID)
			if err != nil {
				return fail("nv_read_failed", err)
			}
			out.Items[w.ID] = value
			if value != w.Expected {
				return fail("nv_conflict", errors.New("nv_conflict"))
			}
		}
		for _, w := range req.Writes {
			if err := ctx.Err(); err != nil {
				return fail("nv_write_failed", err)
			}
			if w.Expected == w.Next {
				continue
			}
			if err := io.Write(ctx, w.ID, w.Expected, w.Next); err != nil {
				return fail("nv_write_failed", err)
			}
			value, err := io.Read(ctx, w.ID)
			if err != nil || value != w.Next {
				return fail("nv_readback_failed", errors.New("nv_readback_failed"))
			}
			out.Items[w.ID] = value
			out.Changed = append(out.Changed, w.ID)
		}
	} else {
		if err := io.Sync(ctx); err != nil {
			return fail("nv_sync_failed", err)
		}
	}
	out.OK = true
	return out, nil
}

func replaceLegacyVoicePrefix(current []byte, value string) ([]byte, error) {
	replacement, err := hex.DecodeString(value)
	if err != nil || len(current) != 128 || len(replacement) != 8 {
		return nil, errors.New("invalid_nv_value")
	}
	result := append([]byte(nil), current...)
	copy(result[:8], replacement)
	return result, nil
}
