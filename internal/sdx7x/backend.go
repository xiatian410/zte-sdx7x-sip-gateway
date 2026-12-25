package sdx7x

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kanoqwq/zte_sdx7x-sip-gateway/internal/e5"
)

var (
	numberPattern = regexp.MustCompile(`^\+?[0-9*#]{1,32}$`)
	dtmfPattern   = regexp.MustCompile(`^[0-9A-Da-d*#]{1,16}$`)
)

type trackedCall struct {
	PublicID  string
	ModemID   uint8
	SIM       int
	State     string
	Direction string
	Number    string
}

type ownedJournal struct {
	Session  string `json:"session"`
	PublicID string `json:"public_id"`
	ModemID  uint8  `json:"modem_id"`
	SIM      int    `json:"sim"`
}

// Backend implements gateway.CallBackend for Qualcomm SDX7x (e.g. ZTE TopFlow
// MU5252 / SDX75) using native QMI Voice over AF_QIPCRTR.
type Backend struct {
	DialTransport func(context.Context) (Transport, error)
	StatusPath    string
	JournalPath   string

	mu        sync.Mutex
	transport Transport
	txSeq     uint16
	pending   map[uint16]chan QMIMessage
	session   string
	callSeq   uint64
	calls     map[string]trackedCall
	byModemID map[uint8]string
	owned     string
	activeSIM int
	snapshot  e5.Snapshot
	changes   chan struct{}
}

func NewBackend(statusPath, journalPath string) (*Backend, error) {
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	return &Backend{
		DialTransport: func(ctx context.Context) (Transport, error) {
			return DialQRTRVoice(ctx)
		},
		StatusPath:  statusPath,
		JournalPath: journalPath,
		pending:     map[uint16]chan QMIMessage{},
		session:     hex.EncodeToString(nonce[:]),
		calls:       map[string]trackedCall{},
		byModemID:   map[uint8]string{},
		changes:     make(chan struct{}, 1),
	}, nil
}

func (b *Backend) Changes() <-chan struct{} { return b.changes }

func (b *Backend) signal() {
	select {
	case b.changes <- struct{}{}:
	default:
	}
}

func (b *Backend) nextTxLocked() uint16 {
	b.txSeq++
	if b.txSeq == 0 {
		b.txSeq = 1
	}
	return b.txSeq
}

func (b *Backend) Snapshot() (e5.Snapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.snapshot.ObserverReady {
		return e5.Snapshot{}, errors.New("sdx7x_voice_observer_unavailable")
	}
	s := b.snapshot
	s.Calls = append([]e5.Call(nil), s.Calls...)
	for i := range s.Calls {
		if s.Calls[i].Card != nil {
			v := *s.Calls[i].Card
			s.Calls[i].Card = &v
		}
	}
	return s, nil
}

// Observe maintains the QRTR connection to QMI Voice, subscribes to call status
// indications, and dispatches incoming/outgoing call state changes without polling.
func (b *Backend) Observe(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		err := b.runSession(ctx)
		b.markUnavailable()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			log.Printf("sdx7x voice observer disconnected: %v", err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(2 * time.Second):
			}
		}
	}
}

func (b *Backend) runSession(ctx context.Context) error {
	tr, err := b.DialTransport(ctx)
	if err != nil {
		return err
	}
	b.mu.Lock()
	b.transport = tr
	b.pending = map[uint16]chan QMIMessage{}
	b.mu.Unlock()
	defer func() {
		_ = tr.Close()
		b.mu.Lock()
		if b.transport == tr {
			b.transport = nil
		}
		for tx, ch := range b.pending {
			close(ch)
			delete(b.pending, tx)
		}
		b.mu.Unlock()
	}()

	recvErr := make(chan error, 1)
	go func() {
		for {
			msg, e := tr.Recv(ctx)
			if e != nil {
				recvErr <- e
				return
			}
			b.handleMessage(msg)
		}
	}()

	initCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if bresp, berr := b.rpc(initCtx, func(tx uint16) QMIMessage { return BuildBindSubscription(tx, 0) }); berr != nil {
		log.Printf("sdx7x init bind_sub slot=0 rpc err: %v", berr)
	} else if rerr := bresp.ResultError(); rerr != nil {
		log.Printf("sdx7x init bind_sub slot=0 qmi err: %v", rerr)
	} else {
		log.Printf("sdx7x init bind_sub slot=0 OK")
	}
	if _, err := b.rpc(initCtx, BuildIndicationRegister); err != nil {
		log.Printf("sdx7x voice indication register warning: %v", err)
	}
	resp, err := b.rpc(initCtx, BuildGetAllCallInfo)
	if err != nil {
		return err
	}
	calls, err := ParseAllCallStatus(resp)
	if err != nil {
		// Qualcomm MPSS returns QMI_ERR_INFORMATION_UNAVAILABLE (0x004a) or
		// similar when there are zero active calls; treat as an empty call list.
		if strings.HasPrefix(err.Error(), "qmi_error_") {
			calls = nil
		} else {
			return err
		}
	}
	b.applyCalls(calls, true)

	select {
	case <-ctx.Done():
		return nil
	case err := <-recvErr:
		return err
	}
}

func (b *Backend) handleMessage(msg QMIMessage) {
	if msg.Flags == QMIFlagResponse {
		b.mu.Lock()
		ch, ok := b.pending[msg.TxID]
		if ok {
			delete(b.pending, msg.TxID)
		}
		b.mu.Unlock()
		if ok {
			ch <- msg
			close(ch)
		}
		return
	}
	if msg.Flags == QMIFlagIndication && msg.MsgID == MsgAllCallStatusInd {
		if calls, err := ParseAllCallStatus(msg); err == nil {
			log.Printf("sdx7x all_call_status_ind calls=%d %+v", len(calls), calls)
			b.applyCalls(calls, true)
		} else {
			log.Printf("sdx7x all_call_status_ind parse err: %v", err)
		}
	}
}

func (b *Backend) rpc(ctx context.Context, build func(uint16) QMIMessage) (QMIMessage, error) {
	b.mu.Lock()
	tr := b.transport
	if tr == nil {
		b.mu.Unlock()
		return QMIMessage{}, errors.New("sdx7x_voice_transport_unavailable")
	}
	tx := b.nextTxLocked()
	ch := make(chan QMIMessage, 1)
	b.pending[tx] = ch
	b.mu.Unlock()

	msg := build(tx)
	if err := tr.Send(ctx, msg); err != nil {
		b.mu.Lock()
		delete(b.pending, tx)
		b.mu.Unlock()
		return QMIMessage{}, err
	}
	select {
	case resp, ok := <-ch:
		if !ok {
			return QMIMessage{}, errors.New("sdx7x_voice_transport_closed")
		}
		return resp, nil
	case <-ctx.Done():
		b.mu.Lock()
		delete(b.pending, tx)
		b.mu.Unlock()
		return QMIMessage{}, ctx.Err()
	}
}

func (b *Backend) markUnavailable() {
	b.mu.Lock()
	b.snapshot.ObserverReady = false
	b.snapshot.Available = false
	b.snapshot.Updated = float64(time.Now().UnixNano()) / 1e9
	_ = b.publishLocked()
	b.mu.Unlock()
	b.signal()
}

func (b *Backend) applyCalls(qmiCalls []QMICall, ready bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	seenModem := map[uint8]bool{}
	active := false
	list := make([]e5.Call, 0, len(qmiCalls))
	for _, qc := range qmiCalls {
		if qc.State == "terminated" {
			continue
		}
		seenModem[qc.ID] = true
		pubID, exists := b.byModemID[qc.ID]
		if !exists {
			b.callSeq++
			pubID = fmt.Sprintf("sdx7x-%s-%d", b.session[:8], b.callSeq)
			b.byModemID[qc.ID] = pubID
		}
		sim := b.activeSIM
		if prev, ok := b.calls[pubID]; ok {
			sim = prev.SIM
		}
		tc := trackedCall{
			PublicID:  pubID,
			ModemID:   qc.ID,
			SIM:       sim,
			State:     qc.State,
			Direction: qc.Direction,
			Number:    qc.Number,
		}
		b.calls[pubID] = tc
		if qc.State == "active" {
			active = true
		}
		cardCopy := sim
		list = append(list, e5.Call{
			ID:        pubID,
			Path:      "qrtr://voice/" + strconv.Itoa(int(qc.ID)),
			State:     qc.State,
			Direction: qc.Direction,
			Card:      &cardCopy,
			Number:    qc.Number,
		})
	}
	for mid, pubID := range b.byModemID {
		if !seenModem[mid] {
			delete(b.byModemID, mid)
			delete(b.calls, pubID)
			if b.owned == pubID {
				b.owned = ""
				b.clearJournal()
			}
		}
	}
	b.snapshot = e5.Snapshot{
		Available:     ready,
		AudioActive:   active,
		ObserverReady: ready,
		Updated:       float64(time.Now().UnixNano()) / 1e9,
		Calls:         list,
	}
	_ = b.publishLocked()
	b.signal()
}

func (b *Backend) publishLocked() error {
	if b.StatusPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(b.StatusPath), 0755); err != nil {
		return err
	}
	raw, err := json.Marshal(b.snapshot)
	if err != nil {
		return err
	}
	tmp := b.StatusPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, b.StatusPath)
}

func (b *Backend) Dial(ctx context.Context, number string, sim int) (string, error) {
	if !numberPattern.MatchString(number) || sim < 0 || sim > 1 {
		return "", errors.New("invalid_call_target")
	}
	b.mu.Lock()
	if !b.snapshot.ObserverReady {
		b.mu.Unlock()
		return "", errors.New("sdx7x_voice_observer_unavailable")
	}
	if len(b.snapshot.Calls) > 0 {
		b.mu.Unlock()
		return "", errors.New("cellular_call_busy")
	}
	b.activeSIM = sim
	b.mu.Unlock()

	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if bresp, berr := b.rpc(callCtx, func(tx uint16) QMIMessage { return BuildBindSubscription(tx, sim) }); berr != nil {
		log.Printf("sdx7x bind_sub slot=%d rpc err: %v", sim, berr)
	} else if rerr := bresp.ResultError(); rerr != nil {
		log.Printf("sdx7x bind_sub slot=%d qmi err: %v", sim, rerr)
	} else {
		log.Printf("sdx7x bind_sub slot=%d OK", sim)
	}

	resp, err := b.rpc(callCtx, func(tx uint16) QMIMessage { return BuildDialCallWithType(tx, number, 0x00) })
	if err != nil {
		log.Printf("sdx7x dial slot=%d type=0x00 rpc error: %v", sim, err)
		return "", fmt.Errorf("dial_call_failed: %w", err)
	}
	modemID, err := ParseDialCallID(resp)
	if err != nil {
		if cer, ok := ParseCallEndReason(resp); ok {
			log.Printf("sdx7x dial slot=%d type=0x00 qmi rejected: %v call_end_reason=0x%04x (tlvs=%d), retrying VOICE_IP (0x08)", sim, err, cer, len(resp.TLVs))
		} else {
			log.Printf("sdx7x dial slot=%d type=0x00 qmi rejected: %v (tlvs=%d), retrying VOICE_IP (0x08)", sim, err, len(resp.TLVs))
		}
		resp2, err2 := b.rpc(callCtx, func(tx uint16) QMIMessage { return BuildDialCallWithType(tx, number, 0x08) })
		if err2 != nil {
			log.Printf("sdx7x dial slot=%d type=0x08 rpc error: %v", sim, err2)
			return "", fmt.Errorf("dial_call_failed: %w", err2)
		}
		modemID, err = ParseDialCallID(resp2)
		if err != nil {
			if cer, ok := ParseCallEndReason(resp2); ok {
				log.Printf("sdx7x dial slot=%d type=0x08 qmi rejected: %v call_end_reason=0x%04x (tlvs=%d)", sim, err, cer, len(resp2.TLVs))
			} else {
				log.Printf("sdx7x dial slot=%d type=0x08 qmi rejected: %v (tlvs=%d)", sim, err, len(resp2.TLVs))
			}
			return "", err
		}
	}

	b.mu.Lock()
	pubID, exists := b.byModemID[modemID]
	if !exists {
		b.callSeq++
		pubID = fmt.Sprintf("sdx7x-%s-%d", b.session[:8], b.callSeq)
		b.byModemID[modemID] = pubID
		b.calls[pubID] = trackedCall{
			PublicID:  pubID,
			ModemID:   modemID,
			SIM:       sim,
			State:     "dialing",
			Direction: "outgoing",
			Number:    number,
		}
	}
	b.owned = pubID
	b.saveJournal(ownedJournal{Session: b.session, PublicID: pubID, ModemID: modemID, SIM: sim})
	b.mu.Unlock()
	return pubID, nil
}

func (b *Backend) Action(ctx context.Context, id, action string) error {
	if action != "accept" && action != "hangup" {
		return errors.New("invalid_call_action")
	}
	b.mu.Lock()
	tc, ok := b.calls[id]
	b.mu.Unlock()
	if !ok {
		return errors.New("call_not_found")
	}
	callCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	var resp QMIMessage
	var err error
	if action == "accept" {
		resp, err = b.rpc(callCtx, func(tx uint16) QMIMessage { return BuildAnswerCall(tx, tc.ModemID) })
		if err == nil {
			if err = resp.ResultError(); err == nil {
				b.mu.Lock()
				b.owned = id
				b.saveJournal(ownedJournal{Session: b.session, PublicID: id, ModemID: tc.ModemID, SIM: tc.SIM})
				b.mu.Unlock()
			}
		}
		return err
	}
	resp, err = b.rpc(callCtx, func(tx uint16) QMIMessage { return BuildEndCall(tx, tc.ModemID) })
	if err != nil {
		return err
	}
	if err = resp.ResultError(); err != nil {
		return err
	}
	b.mu.Lock()
	if b.owned == id {
		b.owned = ""
		b.clearJournal()
	}
	b.mu.Unlock()
	return nil
}

// RejectIncoming ends only the identified still-ringing incoming call.
// Active, outgoing and other-slot calls are never touched.
func (b *Backend) RejectIncoming(ctx context.Context, id string, slot int) error {
	if id == "" || len(id) > 256 || slot < 0 || slot > 1 {
		return errors.New("invalid_call_target")
	}
	snap, err := b.Snapshot()
	if err != nil {
		return err
	}
	if !snap.ObserverReady {
		return errors.New("call_no_longer_ringing")
	}
	for _, call := range snap.Calls {
		if call.ID == id && call.Card != nil && *call.Card == slot && call.Direction == "incoming" && (call.State == "ringing-in" || call.State == "waiting") {
			return b.Action(ctx, id, "hangup")
		}
	}
	return errors.New("call_no_longer_ringing")
}

func (b *Backend) DTMF(ctx context.Context, id, digits string) error {
	digits = strings.TrimSpace(digits)
	if !dtmfPattern.MatchString(digits) {
		return errors.New("invalid_dtmf_digits")
	}
	b.mu.Lock()
	tc, ok := b.calls[id]
	b.mu.Unlock()
	if !ok || tc.State != "active" {
		return errors.New("call_not_active")
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := b.rpc(callCtx, func(tx uint16) QMIMessage { return BuildBurstDTMF(tx, tc.ModemID, digits) })
	if err != nil {
		return err
	}
	return resp.ResultError()
}

func (b *Backend) Recover(ctx context.Context) error {
	if b.JournalPath == "" {
		return nil
	}
	raw, err := os.ReadFile(b.JournalPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var j ownedJournal
	if json.Unmarshal(raw, &j) != nil {
		b.clearJournal()
		return nil
	}
	// Do not blindly end an arbitrary call after a restart; QMI modem call IDs
	// are small integers (1..7) that can be reused by unrelated calls.
	b.clearJournal()
	return nil
}

func (b *Backend) saveJournal(j ownedJournal) {
	if b.JournalPath == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(b.JournalPath), 0755)
	if raw, err := json.Marshal(j); err == nil {
		_ = os.WriteFile(b.JournalPath, raw, 0600)
	}
}

func (b *Backend) clearJournal() {
	if b.JournalPath != "" {
		_ = os.Remove(b.JournalPath)
	}
}
