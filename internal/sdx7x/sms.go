package sdx7x

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kanoqwq/zte_sdx7x-sip-gateway/internal/e5"
)

const (
	DefaultQMIBinary  = "/usr/bin/u60pro-qmi"
	DefaultCellCache  = "/tmp/u60pro-cell.json"
)

// SMS adapts Qualcomm SDX7x SMS operations to TopFlow's existing u60pro-qmi
// binary and u60pro-celld cache (/tmp/u60pro-cell.json). It never deletes or
// marks messages read in the modem/SIM store.
type SMS struct {
	QMIBinary string
	CachePath string
	Run       func(ctx context.Context, args ...string) ([]byte, error)
}

func (s SMS) SendSMS(ctx context.Context, number, text string, sim int) error {
	if !numberPattern.MatchString(number) || sim < 0 || sim > 1 || !utf8.ValidString(text) || len([]rune(text)) == 0 || len([]rune(text)) > 1000 {
		return errors.New("invalid_sms")
	}
	bin := s.QMIBinary
	if bin == "" {
		bin = DefaultQMIBinary
	}
	args := []string{"-S", strconv.Itoa(sim + 1), "sms-send", number, text}
	var out []byte
	var err error
	if s.Run != nil {
		out, err = s.Run(ctx, args...)
	} else {
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
		out, err = cmd.CombinedOutput()
	}
	if err != nil {
		// Never automatically retry an ambiguous SMS submission.
		return errors.New("sms_result_unknown")
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed != "" && strings.HasPrefix(trimmed, "{") {
		var resp struct {
			OK    *bool  `json:"ok"`
			Error string `json:"error"`
		}
		if json.Unmarshal([]byte(trimmed), &resp) == nil {
			if resp.OK != nil && !*resp.OK {
				return errors.New("sms_submission_failed")
			}
			if resp.Error != "" {
				return errors.New("sms_submission_failed")
			}
		}
	}
	return nil
}

// ReadInbox reads incoming SMS messages from u60pro-celld's JSON cache without
// mutating or deleting stored messages.
func (s SMS) ReadInbox() ([]e5.SMS, error) {
	path := s.CachePath
	if path == "" {
		path = DefaultCellCache
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var cache struct {
		SimSlot int `json:"sim_slot"`
		SMS     []struct {
			ID        int64  `json:"id"`
			Number    string `json:"number"`
			Text      string `json:"text"`
			Date      string `json:"date"`
			Time      string `json:"time"`
			Direction string `json:"direction"`
			Dir       string `json:"dir"`
			Sent      bool   `json:"sent"`
			Slot      *int   `json:"slot"`
		} `json:"sms"`
	}
	if err := json.NewDecoder(io.LimitReader(f, 16*1024*1024)).Decode(&cache); err != nil {
		return nil, err
	}
	defaultCard := 0
	if cache.SimSlot == 2 {
		defaultCard = 1
	}
	out := make([]e5.SMS, 0, len(cache.SMS))
	for _, m := range cache.SMS {
		dir := strings.ToLower(strings.TrimSpace(m.Direction))
		if dir == "" {
			dir = strings.ToLower(strings.TrimSpace(m.Dir))
		}
		switch dir {
		case "in", "incoming":
			dir = "incoming"
		case "out", "outgoing", "sent":
			dir = "outgoing"
		case "":
			if m.Sent {
				dir = "outgoing"
			} else {
				dir = "incoming"
			}
		}
		card := defaultCard
		if m.Slot != nil && (*m.Slot == 1 || *m.Slot == 2) {
			card = *m.Slot - 1
		}
		ts := m.Date
		if ts == "" {
			ts = m.Time
		}
		out = append(out, e5.SMS{
			ID:        m.ID,
			Card:      card,
			Number:    m.Number,
			Text:      m.Text,
			Time:      ts,
			Direction: dir,
		})
	}
	return out, nil
}
