//go:build linux

package media

import (
	"errors"
	"strings"
)

const (
	SDX7xTrialEvidence      = "Pending kernel ALSA + AudioReach/GPR (modem_apps) bring-up and real bidirectional voice validation on ZTE TopFlow (MU5252 / SDX75)"
	U60ProValidatedEvidence = "U60 Pro (MU5250 / SDX75) AudioReach PAL VOICEMMODE1 8 kHz bidirectional WebRTC speech and isolated downlink voicemail capture verified 2026-12-24"
)

// SDX7xProfile returns the default media profile for Qualcomm SDX75/SDX72
// boards. U60 Pro (MU5250) passed bidirectional speech and voicemail downlink
// capture acceptance; unverified boards remain Validated: false until tested.
func SDX7xProfile(model string) Profile {
	if model == "" {
		model = "topflow"
	}
	compatible := "qcom,sdx75"
	if model == "topflow" {
		compatible = "zte,mu5252"
	}
	validated := false
	evidence := SDX7xTrialEvidence
	if model == "u60pro" {
		validated = true
		evidence = U60ProValidatedEvidence
	}
	return Profile{
		Backend:        "sdx7x",
		Version:        1,
		Validated:      validated,
		Evidence:       evidence,
		Compatible:     compatible,
		Model:          model,
		Playback:       "VOICEMMODE1p",
		Capture:        "VOICEMMODE1c",
		PlaybackRate:   8000,
		PlaybackPeriod: 160,
		CaptureRate:    8000,
		CapturePeriod:  160,
		Routes:         []Route{},
	}
}

func validateSDX7xProfile(p Profile) error {
	if p.Backend != "sdx7x" || (p.Compatible != "zte,mu5252" && p.Compatible != "zte,mu5250" && p.Compatible != "qcom,sdx75" && p.Compatible != "qcom,sdx72") {
		return errors.New("invalid_sdx7x_media_profile")
	}
	if strings.TrimSpace(p.Playback) == "" || strings.TrimSpace(p.Capture) == "" {
		return errors.New("unsupported_media_geometry")
	}
	if (p.PlaybackRate != 8000 && p.PlaybackRate != 16000) || (p.CaptureRate != 8000 && p.CaptureRate != 16000) {
		return errors.New("unsupported_media_geometry")
	}
	if p.PlaybackPeriod <= 0 || p.CapturePeriod <= 0 {
		return errors.New("unsupported_media_geometry")
	}
	return nil
}
