package sdx7x

import (
	"context"
	"errors"
	"testing"
)

type fakeNV struct {
	values map[string]VoiceNVValue
	writes []string
	fail   string
}

func (f *fakeNV) Read(_ context.Context, id string) (VoiceNVValue, error) { return f.values[id], nil }
func (f *fakeNV) Write(_ context.Context, id string, expected, next VoiceNVValue) error {
	if f.fail == id {
		return errors.New("injected")
	}
	if f.values[id] != expected {
		return errors.New("conflict")
	}
	f.values[id] = next
	f.writes = append(f.writes, id)
	return nil
}
func (f *fakeNV) Sync(context.Context) error { return nil }
func TestVoiceNVScopedCAS(t *testing.T) {
	const sms = "/nv/item_files/modem/mmode/sms_only"
	const usage = "/nv/item_files/modem/mmode/ue_usage_setting"
	one := VoiceNVValue{true, "01"}
	zero := VoiceNVValue{true, "00"}
	f := &fakeNV{values: map[string]VoiceNVValue{sms: one, usage: one, "unrelated": {true, "abcd"}}}
	req := VoiceNVRequest{Action: "apply", Writes: []VoiceNVWrite{{sms, one, zero}, {usage, zero, one}}}
	if out, err := executeVoiceNV(context.Background(), req, f); err == nil || out.Error != "nv_conflict" || len(f.writes) != 0 {
		t.Fatal("batch preflight modified data", out, err)
	}
	req.Writes[1] = VoiceNVWrite{usage, one, zero}
	if out, err := executeVoiceNV(context.Background(), req, f); err != nil || !out.OK || len(f.writes) != 2 || f.values["unrelated"].Value != "abcd" {
		t.Fatal(out, err)
	}
}
func TestVoiceNVRejectsForeignOrDuplicateIDs(t *testing.T) {
	val := VoiceNVValue{true, "00"}
	for _, writes := range [][]VoiceNVWrite{
		{{"nv:999", val, val}},
		{{"/nv/item_files/rf/band_pref", val, val}},
		{{VoiceNVLegacyID, VoiceNVValue{true, "0000000000000000"}, VoiceNVValue{}}},
		{{"/nv/item_files/ims/IMS_enable", val, val}, {"/nv/item_files/ims/IMS_enable", val, val}},
		{{"/nv/item_files/ims/IMS_enable", val, VoiceNVValue{true, "0000"}}},
	} {
		f := &fakeNV{values: map[string]VoiceNVValue{}}
		if out, err := executeVoiceNV(context.Background(), VoiceNVRequest{Action: "apply", Writes: writes}, f); err == nil || out.Error != "invalid_nv_scope" || len(f.writes) != 0 {
			t.Fatal(out, err)
		}
	}
}
func TestVoiceNVCreatedFileAndPartialFailure(t *testing.T) {
	const sms = "/nv/item_files/modem/mmode/sms_only"
	const usage = "/nv/item_files/modem/mmode/ue_usage_setting"
	zero := VoiceNVValue{true, "00"}
	f := &fakeNV{values: map[string]VoiceNVValue{sms: {}, usage: {}}, fail: usage}
	req := VoiceNVRequest{Action: "apply", Writes: []VoiceNVWrite{{sms, VoiceNVValue{}, zero}, {usage, VoiceNVValue{}, zero}}}
	out, err := executeVoiceNV(context.Background(), req, f)
	if err == nil || out.Error != "nv_write_failed" || len(out.Changed) != 1 || out.Changed[0] != sms {
		t.Fatal(out, err)
	}
	f.fail = ""
	out, err = executeVoiceNV(context.Background(), VoiceNVRequest{Action: "apply", Writes: []VoiceNVWrite{{sms, zero, VoiceNVValue{}}}}, f)
	if err != nil || f.values[sms].Present || f.values[usage].Present {
		t.Fatal(out, err)
	}
}

func TestVoiceNVLegacyPreservesOtherPayloadBytes(t *testing.T) {
	raw := make([]byte, 128)
	for i := range raw {
		raw[i] = byte(i + 1)
	}
	next, err := replaceLegacyVoicePrefix(raw, "0102000000000000")
	if err != nil {
		t.Fatal(err)
	}
	for i := 8; i < 128; i++ {
		if next[i] != raw[i] {
			t.Fatalf("changed unrelated payload byte %d", i)
		}
	}
	if raw[1] != 2 || raw[7] != 8 {
		t.Fatal("mutated original read buffer")
	}
}
func TestVoiceNVForceCanRepairOnlyAnOwnedEmptyFlag(t *testing.T) {
	const id = "/nv/item_files/modem/mmode/sms_only"
	empty := VoiceNVValue{true, ""}
	original := VoiceNVValue{true, "01"}
	f := &fakeNV{values: map[string]VoiceNVValue{id: empty}}
	out, err := executeVoiceNV(context.Background(), VoiceNVRequest{Action: "apply", Writes: []VoiceNVWrite{{id, empty, original}}}, f)
	if err != nil || !out.OK || f.values[id] != original {
		t.Fatal(out, err)
	}
}
