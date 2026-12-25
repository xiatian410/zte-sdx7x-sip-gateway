package sdx7x

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"
)

// AudioReport summarizes Qualcomm SDX7x (e.g. ZTE TopFlow MU5252 / SDX75)
// kernel audio/GPR/ALSA readiness.
type AudioReport struct {
	Platform             string   `json:"platform"`
	ModemState           string   `json:"modem_state"`
	ModemAppsChannel     bool     `json:"modem_apps_channel"`
	ModemAppsDriver      string   `json:"modem_apps_driver,omitempty"`
	AudPasthruModem      bool     `json:"aud_pasthru_modem"`
	DMAHeapAudio         bool     `json:"dma_heap_audio"`
	ALSAProcPresent      bool     `json:"alsa_proc_present"`
	SoundCards           []string `json:"sound_cards"`
	PCMEndpoints         []string `json:"pcm_endpoints"`
	VoiceNVReady         bool     `json:"voice_nv_ready"`
	ServiceRegistryReady bool     `json:"service_registry_ready"`
	AGMServerReady       bool     `json:"agm_server_ready"`
	KernelReady          bool     `json:"kernel_ready"`
	Ready                bool     `json:"ready"`
	MissingRequirements  []string `json:"missing_requirements"`
}

// Inspect checks the live filesystem (or a test fs.FS) for SDX75 audio kernel
// and userspace prerequisites without touching hardware.
func Inspect(root fs.FS) AudioReport {
	r := AudioReport{
		Platform:            "qcom,sdx75",
		SoundCards:          []string{},
		PCMEndpoints:        []string{},
		MissingRequirements: []string{},
	}
	if raw, err := fs.ReadFile(root, "sys/class/remoteproc/remoteproc0/state"); err == nil {
		r.ModemState = strings.TrimSpace(string(raw))
	}
	if entries, err := fs.ReadDir(root, "sys/bus/rpmsg/devices"); err == nil {
		for _, e := range entries {
			if strings.Contains(e.Name(), "modem_apps") {
				r.ModemAppsChannel = true
				drvPath := path.Join("sys/bus/rpmsg/devices", e.Name(), "driver")
				if link, e2 := readLinkIfOS(root, drvPath); e2 == nil && link != "" {
					r.ModemAppsDriver = path.Base(link)
				} else if _, e2 := fs.Stat(root, drvPath); e2 == nil {
					r.ModemAppsDriver = "bound"
				}
				break
			}
		}
	}
	if cardsRaw, err := fs.ReadFile(root, "proc/asound/cards"); err == nil {
		r.ALSAProcPresent = true
		for _, line := range strings.Split(string(cardsRaw), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "---") {
				r.SoundCards = append(r.SoundCards, trimmed)
			}
		}
	}
	if pcmRaw, err := fs.ReadFile(root, "proc/asound/pcm"); err == nil {
		for _, line := range strings.Split(string(pcmRaw), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" {
				r.PCMEndpoints = append(r.PCMEndpoints, trimmed)
			}
		}
	}
	if _, err := fs.Stat(root, "dev/aud_pasthru_modem"); err == nil {
		r.AudPasthruModem = true
	}
	if _, err := fs.Stat(root, "dev/dma_heap/qcom,audio"); err == nil {
		r.DMAHeapAudio = true
	}
	if _, err := fs.Stat(root, "tmp/mbb_agm_server_ready"); err == nil {
		r.AGMServerReady = true
	}

	if r.ModemState != "running" {
		r.MissingRequirements = append(r.MissingRequirements, "mpss_remoteproc_not_running")
	}
	if !r.ModemAppsChannel {
		r.MissingRequirements = append(r.MissingRequirements, "missing_modem_apps_glink_channel")
	} else if r.ModemAppsDriver == "" {
		r.MissingRequirements = append(r.MissingRequirements, "unbound_modem_apps_gpr_driver")
	}
	if !r.AudPasthruModem {
		r.MissingRequirements = append(r.MissingRequirements, "missing_aud_pasthru_modem")
	}
	if !r.DMAHeapAudio {
		r.MissingRequirements = append(r.MissingRequirements, "missing_dma_heap_qcom_audio")
	}
	if !r.ALSAProcPresent {
		r.MissingRequirements = append(r.MissingRequirements, "missing_kernel_alsa_subsystem")
	} else if len(r.SoundCards) == 0 {
		r.MissingRequirements = append(r.MissingRequirements, "missing_sdx75_sound_card")
	}
	r.KernelReady = len(r.MissingRequirements) == 0
	if !r.AGMServerReady {
		r.MissingRequirements = append(r.MissingRequirements, "missing_agm_userspace_service")
	}
	var registry struct {
		Version         int  `json:"version"`
		PID             int  `json:"pid"`
		Mapped          bool `json:"mapped"`
		Advertised      bool `json:"advertised"`
		AudioReady      bool `json:"audio_ready"`
		ModemSubscribed bool `json:"modem_subscribed"`
		Ready           bool `json:"ready"`
	}
	if raw, err := fs.ReadFile(root, "run/e5-sip/servreg.json"); err == nil && json.Unmarshal(raw, &registry) == nil && registry.Version == 1 && registry.PID > 1 && registry.Mapped && registry.Advertised && registry.AudioReady && registry.ModemSubscribed && registry.Ready {
		cmdline, _ := fs.ReadFile(root, "proc/"+strconv.Itoa(registry.PID)+"/cmdline")
		args := strings.Split(string(cmdline), "\x00")
		if len(args) >= 2 && args[0] == "/usr/bin/ucode" && args[1] == "/usr/share/e5-sip/servreg/service.uc" {
			r.ServiceRegistryReady = true
		}
	}
	if !r.ServiceRegistryReady {
		r.MissingRequirements = append(r.MissingRequirements, "missing_audio_service_registry")
	}
	var nv struct {
		Version int    `json:"version"`
		Enabled bool   `json:"enabled"`
		Phase   string `json:"phase"`
	}
	if raw, err := fs.ReadFile(root, "etc/e5-sip/nv-journal.json"); err == nil && json.Unmarshal(raw, &nv) == nil && nv.Version == 1 && nv.Enabled && nv.Phase == "enabled" {
		r.VoiceNVReady = true
	}
	if !r.VoiceNVReady {
		r.MissingRequirements = append(r.MissingRequirements, "voice_nv_disabled_or_pending")
	}
	r.Ready = len(r.MissingRequirements) == 0
	return r
}

func readLinkIfOS(root fs.FS, rel string) (string, error) {
	if _, ok := root.(fs.ReadLinkFS); ok {
		return root.(fs.ReadLinkFS).ReadLink(rel)
	}
	// Fallback for os.DirFS("/")
	return os.Readlink("/" + rel)
}

// AudioManager exposes a Ready() hook compatible with media.ALSA.
type AudioManager struct {
	Root fs.FS
}

func (m AudioManager) Ready() error {
	root := m.Root
	if root == nil {
		root = os.DirFS("/")
	}
	rep := Inspect(root)
	if !rep.VoiceNVReady {
		return errors.New("sdx7x_voice_nv_disabled_or_pending")
	}
	if !rep.Ready {
		return errors.New("sdx7x_audio_unavailable:" + strings.Join(rep.MissingRequirements, ","))
	}
	return nil
}
