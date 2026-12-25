package sdx7x

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

type fakeTransport struct {
	sent   chan QMIMessage
	recv   chan QMIMessage
	closed chan struct{}
}

func newFakeTransport() *fakeTransport {
	return &fakeTransport{
		sent:   make(chan QMIMessage, 16),
		recv:   make(chan QMIMessage, 16),
		closed: make(chan struct{}),
	}
}

func (f *fakeTransport) Send(ctx context.Context, msg QMIMessage) error {
	select {
	case f.sent <- msg:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeTransport) Recv(ctx context.Context) (QMIMessage, error) {
	select {
	case msg, ok := <-f.recv:
		if !ok {
			return QMIMessage{}, context.Canceled
		}
		return msg, nil
	case <-f.closed:
		return QMIMessage{}, context.Canceled
	case <-ctx.Done():
		return QMIMessage{}, ctx.Err()
	}
}

func (f *fakeTransport) Close() error {
	select {
	case <-f.closed:
	default:
		close(f.closed)
	}
	return nil
}

func qmiOKTLV() TLV {
	return TLV{Type: 0x02, Value: []byte{0x00, 0x00, 0x00, 0x00}}
}

func buildAllCallStatusInd(id, state, dir uint8, number string) QMIMessage {
	callInfo := []byte{1, id, state, 0x00, dir, 0x06, 0x00, 0x00}
	numVal := append([]byte{1, id, 0x00, uint8(len(number))}, []byte(number)...)
	return QMIMessage{
		Flags: QMIFlagIndication,
		TxID:  0,
		MsgID: MsgAllCallStatusInd,
		TLVs: []TLV{
			{Type: 0x01, Value: callInfo},
			{Type: 0x10, Value: numVal},
		},
	}
}

func TestQMIEncodeDecodeAndParseAllCallStatus(t *testing.T) {
	ind := buildAllCallStatusInd(2, 0x02, 0x02, "+8613800138000")
	raw := ind.Encode()
	decoded, err := DecodeQMIMessage(raw)
	if err != nil {
		t.Fatalf("DecodeQMIMessage: %v", err)
	}
	if decoded.MsgID != MsgAllCallStatusInd || decoded.Flags != QMIFlagIndication {
		t.Fatalf("unexpected header: %+v", decoded)
	}
	calls, err := ParseAllCallStatus(decoded)
	if err != nil {
		t.Fatalf("ParseAllCallStatus: %v", err)
	}
	if len(calls) != 1 || calls[0].ID != 2 || calls[0].State != "ringing-in" || calls[0].Direction != "incoming" || calls[0].Number != "+8613800138000" {
		t.Fatalf("unexpected parsed calls: %+v", calls)
	}
}

func TestQMIResultError(t *testing.T) {
	errVal := make([]byte, 4)
	binary.LittleEndian.PutUint16(errVal[0:2], 1)
	binary.LittleEndian.PutUint16(errVal[2:4], 0x0047)
	m := QMIMessage{Flags: QMIFlagResponse, TxID: 1, MsgID: MsgDialCall, TLVs: []TLV{{Type: 0x02, Value: errVal}}}
	if err := m.ResultError(); err == nil || !strings.Contains(err.Error(), "0x0047") {
		t.Fatalf("expected qmi error 0x0047, got %v", err)
	}
}

func TestBackendObserveDialAnswerDTMFHangup(t *testing.T) {
	dir := t.TempDir()
	b, err := NewBackend(filepath.Join(dir, "voice.json"), filepath.Join(dir, "owned.json"))
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	ft := newFakeTransport()
	b.DialTransport = func(context.Context) (Transport, error) { return ft, nil }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- b.Observe(ctx) }()

	// Respond to BindSubscription, IndicationRegister, and GetAllCallInfo.
	for i := 0; i < 3; i++ {
		req := <-ft.sent
		ft.recv <- QMIMessage{Flags: QMIFlagResponse, TxID: req.TxID, MsgID: req.MsgID, TLVs: []TLV{qmiOKTLV()}}
	}

	// Wait for initial empty snapshot.
	select {
	case <-b.Changes():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial snapshot")
	}
	snap, err := b.Snapshot()
	if err != nil || !snap.ObserverReady || len(snap.Calls) != 0 {
		t.Fatalf("unexpected initial snapshot: %+v err=%v", snap, err)
	}

	// Simulate incoming call indication.
	ft.recv <- buildAllCallStatusInd(3, 0x02, 0x02, "10010")
	select {
	case <-b.Changes():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for incoming call")
	}
	snap, err = b.Snapshot()
	if err != nil || len(snap.Calls) != 1 || snap.Calls[0].State != "ringing-in" || snap.Calls[0].Number != "10010" {
		t.Fatalf("unexpected ringing snapshot: %+v err=%v", snap, err)
	}
	pubID := snap.Calls[0].ID

	// Answer call.
	go func() {
		req := <-ft.sent
		if req.MsgID != MsgAnswerCall {
			t.Errorf("expected AnswerCall, got 0x%04x", req.MsgID)
		}
		ft.recv <- QMIMessage{Flags: QMIFlagResponse, TxID: req.TxID, MsgID: req.MsgID, TLVs: []TLV{qmiOKTLV()}}
	}()
	if err := b.Action(ctx, pubID, "accept"); err != nil {
		t.Fatalf("Action(accept): %v", err)
	}

	// Transition to active and test DTMF.
	ft.recv <- buildAllCallStatusInd(3, 0x03, 0x02, "10010")
	<-b.Changes()
	go func() {
		req := <-ft.sent
		if req.MsgID != MsgBurstDTMF {
			t.Errorf("expected BurstDTMF, got 0x%04x", req.MsgID)
		}
		ft.recv <- QMIMessage{Flags: QMIFlagResponse, TxID: req.TxID, MsgID: req.MsgID, TLVs: []TLV{qmiOKTLV()}}
	}()
	if err := b.DTMF(ctx, pubID, "123#"); err != nil {
		t.Fatalf("DTMF: %v", err)
	}

	// Hangup.
	go func() {
		req := <-ft.sent
		if req.MsgID != MsgEndCall {
			t.Errorf("expected EndCall, got 0x%04x", req.MsgID)
		}
		ft.recv <- QMIMessage{Flags: QMIFlagResponse, TxID: req.TxID, MsgID: req.MsgID, TLVs: []TLV{qmiOKTLV()}}
	}()
	if err := b.Action(ctx, pubID, "hangup"); err != nil {
		t.Fatalf("Action(hangup): %v", err)
	}

	cancel()
	<-done
}

func TestSMSReadInboxAndSend(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "u60pro-cell.json")
	raw := `{"sim_slot":2,"sms":[{"id":100001,"number":"10010","text":"你好 TopFlow","date":"2026-12-14 03:30:00","unread":1,"dir":"in"},{"id":100002,"number":"10086","text":"CXLL","date":"2026-12-14 03:31:00","unread":0,"dir":"out"}]}`
	if err := os.WriteFile(cache, []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}
	var gotArgs []string
	sms := SMS{
		CachePath: cache,
		Run: func(_ context.Context, args ...string) ([]byte, error) {
			gotArgs = append([]string(nil), args...)
			return []byte(`{"ok":true}`), nil
		},
	}
	msgs, err := sms.ReadInbox()
	if err != nil {
		t.Fatalf("ReadInbox: %v", err)
	}
	if len(msgs) != 2 || msgs[0].Card != 1 || msgs[0].Number != "10010" || msgs[0].Direction != "incoming" || msgs[1].Direction != "outgoing" {
		t.Fatalf("unexpected inbox messages: %+v", msgs)
	}
	if err := sms.SendSMS(context.Background(), "10010", "hello", 1); err != nil {
		t.Fatalf("SendSMS: %v", err)
	}
	if len(gotArgs) != 5 || gotArgs[0] != "-S" || gotArgs[1] != "2" || gotArgs[2] != "sms-send" || gotArgs[3] != "10010" || gotArgs[4] != "hello" {
		t.Fatalf("unexpected u60pro-qmi args: %v", gotArgs)
	}
}

func TestAudioInspectMissingAndReady(t *testing.T) {
	// Case 1: matches live TopFlow 6.12.118 state (no ALSA, unbound modem_apps).
	missingFS := fstest.MapFS{
		"sys/class/remoteproc/remoteproc0/state":                              {Data: []byte("running\n")},
		"sys/bus/rpmsg/devices/4080000.remoteproc:glink-edge.modem_apps/name": {Data: []byte("modem_apps\n")},
	}
	rep := Inspect(missingFS)
	if rep.Ready {
		t.Fatalf("expected not ready, got %+v", rep)
	}
	joined := strings.Join(rep.MissingRequirements, ",")
	for _, want := range []string{"unbound_modem_apps_gpr_driver", "missing_aud_pasthru_modem", "missing_dma_heap_qcom_audio", "missing_kernel_alsa_subsystem", "missing_agm_userspace_service"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing expected diagnostic %q in %v", want, rep.MissingRequirements)
		}
	}

	// Case 2: kernel ALSA + GPR + aud_pasthru_modem + dma_heap + sound card + AGM ready.
	readyFS := fstest.MapFS{
		"sys/class/remoteproc/remoteproc0/state":                                {Data: []byte("running\n")},
		"sys/bus/rpmsg/devices/4080000.remoteproc:glink-edge.modem_apps/driver": {Data: []byte("qcom,gpr")},
		"dev/aud_pasthru_modem":                                                 {Data: []byte{}},
		"dev/dma_heap/qcom,audio":                                               {Data: []byte{}},
		"tmp/mbb_agm_server_ready":                                              {Data: []byte{}},
		"proc/asound/cards":                                                     {Data: []byte(" 0 [sdxtavili2ssndc]: sdx-tavil-i2s-s - sdx-tavil-i2s-snd-card\n")},
		"proc/asound/pcm":                                                       {Data: []byte("00-00: AUXPCM-LPAIF-RX-PRIMARY msm-stub-rx-0 :  : playback 1\n00-01: AUXPCM-LPAIF-TX-PRIMARY msm-stub-tx-1 :  : capture 1\n")},
	}
	rep2 := Inspect(readyFS)
	if !rep2.KernelReady || rep2.Ready {
		t.Fatalf("kernel prerequisites alone must not enable audio: %+v", rep2)
	}
	readyFS["run/e5-sip/servreg.json"] = &fstest.MapFile{Data: []byte(`{"version":1,"pid":42,"mapped":true,"advertised":true,"audio_ready":true,"modem_subscribed":true,"ready":true}`)}
	rep2 = Inspect(readyFS)
	if rep2.Ready {
		t.Fatal("stale registry file enabled audio")
	}
	readyFS["etc/e5-sip/nv-journal.json"] = &fstest.MapFile{Data: []byte(`{"version":1,"enabled":true,"phase":"enabled"}`)}
	readyFS["proc/42/cmdline"] = &fstest.MapFile{Data: []byte("/usr/bin/ucode\x00/usr/share/e5-sip/servreg/service.uc\x00")}
	rep2 = Inspect(readyFS)
	if !rep2.KernelReady || !rep2.Ready {
		t.Fatalf("expected kernel+full ready, got %+v", rep2)
	}
}

func TestBackendRejectIncoming(t *testing.T) {
	dir := t.TempDir()
	b, err := NewBackend(filepath.Join(dir, "voice.json"), filepath.Join(dir, "owned.json"))
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	ft := newFakeTransport()
	b.DialTransport = func(context.Context) (Transport, error) { return ft, nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- b.Observe(ctx) }()
	for i := 0; i < 3; i++ {
		req := <-ft.sent
		ft.recv <- QMIMessage{Flags: QMIFlagResponse, TxID: req.TxID, MsgID: req.MsgID, TLVs: []TLV{qmiOKTLV()}}
	}
	select {
	case <-b.Changes():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial snapshot")
	}

	ft.recv <- buildAllCallStatusInd(3, 0x02, 0x02, "10010")
	select {
	case <-b.Changes():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for incoming call")
	}
	snap, _ := b.Snapshot()
	if len(snap.Calls) != 1 || snap.Calls[0].State != "ringing-in" {
		t.Fatalf("expected one ringing call: %+v", snap.Calls)
	}
	pubID := snap.Calls[0].ID
	slot := 0
	if snap.Calls[0].Card != nil {
		slot = *snap.Calls[0].Card
	}

	// A different slot is never adopted.
	if err := b.RejectIncoming(ctx, pubID, 1-slot); err == nil || err.Error() != "call_no_longer_ringing" {
		t.Fatalf("wrong slot must be refused, got %v", err)
	}

	// Rejecting the ringing call ends it through QMI EndCall.
	go func() {
		req := <-ft.sent
		if req.MsgID != MsgEndCall {
			t.Errorf("expected EndCall, got 0x%04x", req.MsgID)
		}
		ft.recv <- QMIMessage{Flags: QMIFlagResponse, TxID: req.TxID, MsgID: req.MsgID, TLVs: []TLV{qmiOKTLV()}}
	}()
	if err := b.RejectIncoming(ctx, pubID, slot); err != nil {
		t.Fatalf("RejectIncoming: %v", err)
	}

	// Active calls are never affected.
	ft.recv <- buildAllCallStatusInd(4, 0x03, 0x02, "10086")
	select {
	case <-b.Changes():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for active call")
	}
	snap, _ = b.Snapshot()
	activeID := ""
	for _, c := range snap.Calls {
		if c.State == "active" {
			activeID = c.ID
		}
	}
	if activeID == "" {
		t.Fatalf("active call missing: %+v", snap.Calls)
	}
	if err := b.RejectIncoming(ctx, activeID, slot); err == nil || err.Error() != "call_no_longer_ringing" {
		t.Fatalf("active call must be refused, got %v", err)
	}

	cancel()
	<-done
}
