package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"

	"github.com/kanoqwq/zte_sdx7x-sip-gateway/internal/media"
)

func initSDX7xProfile(dir, model string) error {
	p := media.SDX7xProfile(model)
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	target := append(raw, '\n')
	path := filepath.Join(dir, "media.json")
	if previous, err := os.ReadFile(path); err == nil {
		if !p.Validated {
			return nil
		}
		// Promote only the exact historical unvalidated u60pro default after
		// real bidirectional voice and voicemail acceptance. Preserve any
		// user-edited profile, custom keys, or other board models.
		var old map[string]any
		if json.Unmarshal(previous, &old) != nil {
			return nil
		}
		legacy := p
		legacy.Validated = false
		legacy.Evidence = media.SDX7xTrialEvidence
		legacyRaw, _ := json.Marshal(legacy)
		var wanted map[string]any
		_ = json.Unmarshal(legacyRaw, &wanted)
		if !reflect.DeepEqual(old, wanted) {
			return nil
		}
		f, err := os.CreateTemp(dir, ".sdx7x-profile-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if _, err = f.Write(target); err == nil {
			err = f.Sync()
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		return os.Rename(f.Name(), path)
	} else if !os.IsNotExist(err) {
		return err
	}
	return installMediaProfile(dir, target)
}
