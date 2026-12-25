package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/kanoqwq/zte_sdx7x-sip-gateway/internal/media"
)

func TestSDX7xProfileValidationAndU60ProMigration(t *testing.T) {
	if !media.SDX7xProfile("u60pro").Validated {
		t.Fatal("u60pro profile should be validated")
	}
	if media.SDX7xProfile("topflow").Validated {
		t.Fatal("unverified topflow profile must remain unvalidated")
	}

	// Exact legacy u60pro media.json installed on devices before validation promotion.
	legacy := `{
  "backend": "sdx7x",
  "version": 1,
  "validated": false,
  "evidence": "Pending kernel ALSA + AudioReach/GPR (modem_apps) bring-up and real bidirectional voice validation on ZTE TopFlow (MU5252 / SDX75)",
  "compatible": "qcom,sdx75",
  "model": "u60pro",
  "playback": "VOICEMMODE1p",
  "capture": "VOICEMMODE1c",
  "playback_rate": 8000,
  "playback_period": 160,
  "capture_rate": 8000,
  "capture_period": 160,
  "routes": [],
  "echo_cancellation": false
}
`
	dir := t.TempDir()
	path := filepath.Join(dir, "media.json")
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	if err := initSDX7xProfile(dir, "u60pro"); err != nil {
		t.Fatalf("initSDX7xProfile: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var migrated media.Profile
	if err := json.Unmarshal(raw, &migrated); err != nil {
		t.Fatal(err)
	}
	if !migrated.Validated || migrated.Model != "u60pro" || migrated.Evidence != media.U60ProValidatedEvidence {
		t.Fatalf("unexpected migrated profile: %+v", migrated)
	}

	// Custom user edits or extra keys must never be overwritten.
	customDir := t.TempDir()
	customPath := filepath.Join(customDir, "media.json")
	var custom map[string]any
	_ = json.Unmarshal([]byte(legacy), &custom)
	custom["capture_rate"] = float64(16000)
	customRaw, _ := json.Marshal(custom)
	_ = os.WriteFile(customPath, customRaw, 0600)
	if err := initSDX7xProfile(customDir, "u60pro"); err != nil {
		t.Fatal(err)
	}
	afterCustom, _ := os.ReadFile(customPath)
	if !bytes.Equal(customRaw, afterCustom) {
		t.Fatal("customized u60pro profile was overwritten")
	}

	// Unverified topflow default must never be auto-promoted.
	tfDir := t.TempDir()
	if err := initSDX7xProfile(tfDir, "topflow"); err != nil {
		t.Fatal(err)
	}
	tfRaw, _ := os.ReadFile(filepath.Join(tfDir, "media.json"))
	var tfProf media.Profile
	_ = json.Unmarshal(tfRaw, &tfProf)
	if tfProf.Validated {
		t.Fatal("topflow profile unexpectedly promoted")
	}
}
