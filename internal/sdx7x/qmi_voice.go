package sdx7x

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// Qualcomm QMI Voice service (Service ID 0x09) message identifiers.
// Verified on ZTE TopFlow (MU5252 / SDX75) via `qmicli -d qrtr://3 --voice-get-supported-messages`.
const (
	QMIVoiceServiceID = 0x09

	QMIFlagRequest    = 0x00
	QMIFlagResponse   = 0x02
	QMIFlagIndication = 0x04

	MsgIndicationRegister uint16 = 0x0003
	MsgDialCall           uint16 = 0x0020
	MsgEndCall            uint16 = 0x0021
	MsgAnswerCall         uint16 = 0x0022
	MsgGetCallInfo        uint16 = 0x0024
	MsgBurstDTMF          uint16 = 0x0028
	MsgAllCallStatusInd   uint16 = 0x002E
	MsgGetAllCallInfo     uint16 = 0x002F
	MsgBindSubscription   uint16 = 0x0044
)

// TLV represents a standard QMI Type-Length-Value element.
type TLV struct {
	Type  uint8
	Value []byte
}

// QMIMessage represents a QMI service message transported directly over QRTR.
type QMIMessage struct {
	Flags  uint8
	TxID   uint16
	MsgID  uint16
	TLVs   []TLV
}

// QMICall is a single call entry parsed from QMI_VOICE_ALL_CALL_STATUS_IND (0x002E)
// or QMI_VOICE_GET_ALL_CALL_INFO_RESP (0x002F).
type QMICall struct {
	ID        uint8
	State     string
	Direction string
	Number    string
	Type      uint8
	Mode      uint8
}

// Encode serializes a QMI message (7-byte QRTR service header + TLVs).
func (m QMIMessage) Encode() []byte {
	tlvLen := 0
	for _, t := range m.TLVs {
		tlvLen += 3 + len(t.Value)
	}
	buf := make([]byte, 7+tlvLen)
	buf[0] = m.Flags
	binary.LittleEndian.PutUint16(buf[1:3], m.TxID)
	binary.LittleEndian.PutUint16(buf[3:5], m.MsgID)
	binary.LittleEndian.PutUint16(buf[5:7], uint16(tlvLen))
	off := 7
	for _, t := range m.TLVs {
		buf[off] = t.Type
		binary.LittleEndian.PutUint16(buf[off+1:off+3], uint16(len(t.Value)))
		copy(buf[off+3:], t.Value)
		off += 3 + len(t.Value)
	}
	return buf
}

// DecodeQMIMessage parses a raw QRTR QMI service message.
func DecodeQMIMessage(raw []byte) (QMIMessage, error) {
	if len(raw) < 7 {
		return QMIMessage{}, errors.New("qmi_message_truncated")
	}
	m := QMIMessage{
		Flags: raw[0],
		TxID:  binary.LittleEndian.Uint16(raw[1:3]),
		MsgID: binary.LittleEndian.Uint16(raw[3:5]),
	}
	bodyLen := int(binary.LittleEndian.Uint16(raw[5:7]))
	if 7+bodyLen > len(raw) {
		return QMIMessage{}, errors.New("qmi_tlv_length_invalid")
	}
	off := 7
	end := 7 + bodyLen
	for off < end {
		if off+3 > end {
			return QMIMessage{}, errors.New("qmi_tlv_header_truncated")
		}
		t := raw[off]
		l := int(binary.LittleEndian.Uint16(raw[off+1 : off+3]))
		off += 3
		if off+l > end {
			return QMIMessage{}, errors.New("qmi_tlv_value_truncated")
		}
		v := make([]byte, l)
		copy(v, raw[off:off+l])
		m.TLVs = append(m.TLVs, TLV{Type: t, Value: v})
		off += l
	}
	return m, nil
}

// ResultError checks the mandatory QMI Result TLV (0x02) on response messages.
func (m QMIMessage) ResultError() error {
	for _, t := range m.TLVs {
		if t.Type == 0x02 && len(t.Value) >= 4 {
			res := binary.LittleEndian.Uint16(t.Value[0:2])
			code := binary.LittleEndian.Uint16(t.Value[2:4])
			if res != 0 {
				return fmt.Errorf("qmi_error_0x%04x", code)
			}
			return nil
		}
	}
	return nil
}

// FindTLV returns the first TLV value with the given type.
func (m QMIMessage) FindTLV(typ uint8) ([]byte, bool) {
	for _, t := range m.TLVs {
		if t.Type == typ {
			return t.Value, true
		}
	}
	return nil, false
}

// BuildBindSubscription creates a QMI_VOICE_BIND_SUBSCRIPTION_REQ_V02 (0x0044)
// for logical slot 0 (VOICE_SUBS_TYPE_PRIMARY = 0x00) or slot 1
// (VOICE_SUBS_TYPE_SECONDARY = 0x01). TLV 0x01 is a single-byte enum verified
// against stock libqmiservices.so voice_qmi_idl_service_object_v02.
func BuildBindSubscription(txID uint16, slot int) QMIMessage {
	sub := uint8(0x00)
	if slot == 1 {
		sub = 0x01
	}
	return QMIMessage{
		Flags: QMIFlagRequest,
		TxID:  txID,
		MsgID: MsgBindSubscription,
		TLVs:  []TLV{{Type: 0x01, Value: []byte{sub}}},
	}
}

// BuildIndicationRegister enables QMI Voice call/DTMF/handover/codec/control
// indications (0x0003). All flags are 1-byte booleans per voice_service_v02.
func BuildIndicationRegister(txID uint16) QMIMessage {
	return QMIMessage{
		Flags: QMIFlagRequest,
		TxID:  txID,
		MsgID: MsgIndicationRegister,
		TLVs: []TLV{
			{Type: 0x10, Value: []byte{0x01}}, // DTMF events
			{Type: 0x11, Value: []byte{0x01}}, // Voice privacy events
			{Type: 0x12, Value: []byte{0x01}}, // Sups notification events
			{Type: 0x14, Value: []byte{0x01}}, // Handover events
			{Type: 0x15, Value: []byte{0x01}}, // Speech codec events
			{Type: 0x17, Value: []byte{0x01}}, // Call control events
			{Type: 0x18, Value: []byte{0x01}}, // Voice modify events
		},
	}
}

// BuildGetAllCallInfo creates a QMI_VOICE_GET_ALL_CALL_INFO_REQ (0x002F).
func BuildGetAllCallInfo(txID uint16) QMIMessage {
	return QMIMessage{
		Flags: QMIFlagRequest,
		TxID:  txID,
		MsgID: MsgGetAllCallInfo,
	}
}

// BuildDialCall creates a QMI_VOICE_DIAL_CALL_REQ (0x0020) for a voice call
// with an explicit call_type (0x00 = VOICE, 0x08 = VOICE_IP / VoLTE / VoNR).
func BuildDialCall(txID uint16, number string) QMIMessage {
	return BuildDialCallWithType(txID, number, 0x00)
}

func BuildDialCallWithType(txID uint16, number string, callType uint8) QMIMessage {
	return QMIMessage{
		Flags: QMIFlagRequest,
		TxID:  txID,
		MsgID: MsgDialCall,
		TLVs: []TLV{
			{Type: 0x01, Value: []byte(number)}, // Calling number ASCII
			{Type: 0x10, Value: []byte{callType}},
		},
	}
}

// BuildAnswerCall creates a QMI_VOICE_ANSWER_CALL_REQ (0x0022).
func BuildAnswerCall(txID uint16, callID uint8) QMIMessage {
	return QMIMessage{
		Flags: QMIFlagRequest,
		TxID:  txID,
		MsgID: MsgAnswerCall,
		TLVs:  []TLV{{Type: 0x01, Value: []byte{callID}}},
	}
}

// BuildEndCall creates a QMI_VOICE_END_CALL_REQ (0x0021).
func BuildEndCall(txID uint16, callID uint8) QMIMessage {
	return QMIMessage{
		Flags: QMIFlagRequest,
		TxID:  txID,
		MsgID: MsgEndCall,
		TLVs:  []TLV{{Type: 0x01, Value: []byte{callID}}},
	}
}

// BuildBurstDTMF creates a QMI_VOICE_BURST_DTMF_REQ (0x0028).
func BuildBurstDTMF(txID uint16, callID uint8, digits string) QMIMessage {
	val := make([]byte, 2+len(digits))
	val[0] = callID
	val[1] = uint8(len(digits))
	copy(val[2:], digits)
	return QMIMessage{
		Flags: QMIFlagRequest,
		TxID:  txID,
		MsgID: MsgBurstDTMF,
		TLVs:  []TLV{{Type: 0x01, Value: val}},
	}
}

// ParseDialCallID extracts the modem-assigned call ID from QMI_VOICE_DIAL_CALL_RESP.
func ParseDialCallID(m QMIMessage) (uint8, error) {
	if err := m.ResultError(); err != nil {
		return 0, err
	}
	v, ok := m.FindTLV(0x10)
	if !ok || len(v) < 1 {
		return 0, errors.New("qmi_dial_call_id_missing")
	}
	return v[0], nil
}

// ParseCallEndReason extracts the optional Call End Reason TLV (0x14) from
// QMI_VOICE_DIAL_CALL_RESP (0x0020) when present.
func ParseCallEndReason(m QMIMessage) (uint16, bool) {
	v, ok := m.FindTLV(0x14)
	if !ok || len(v) < 2 {
		return 0, false
	}
	return binary.LittleEndian.Uint16(v[0:2]), true
}

// ParseAllCallStatus parses QMI_VOICE_ALL_CALL_STATUS_IND (0x002E) and
// QMI_VOICE_GET_ALL_CALL_INFO_RESP (0x002F) into normalized QMICall records.
func ParseAllCallStatus(m QMIMessage) ([]QMICall, error) {
	if m.Flags == QMIFlagResponse {
		if err := m.ResultError(); err != nil {
			return nil, err
		}
	}
	// TLV 0x01 in 0x002E (Indication), TLV 0x10 in 0x002F (Response) holds Call Information array.
	var callInfoType, remoteNumType uint8
	if m.MsgID == MsgAllCallStatusInd {
		callInfoType = 0x01
		remoteNumType = 0x10
	} else {
		callInfoType = 0x10
		remoteNumType = 0x11
	}

	rawCalls, ok := m.FindTLV(callInfoType)
	if !ok || len(rawCalls) == 0 {
		return nil, nil
	}
	count := int(rawCalls[0])
	// Each call_info2_type_v02 entry is 7 bytes on SDX75:
	// call_id(1), call_state(1), call_type(1), direction(1), mode(1), is_mpty(1), als(1)
	entrySize := 7
	if count > 0 && 1+count*7 != len(rawCalls) && 1+count*8 == len(rawCalls) {
		entrySize = 8
	}
	if 1+count*entrySize > len(rawCalls) {
		return nil, errors.New("qmi_call_info_truncated")
	}
	calls := make([]QMICall, 0, count)
	indexByID := map[uint8]int{}
	for i := 0; i < count; i++ {
		base := 1 + i*entrySize
		id := rawCalls[base]
		state := mapQMICallState(rawCalls[base+1])
		callType := rawCalls[base+2]
		dir := mapQMIDirection(rawCalls[base+3])
		mode := rawCalls[base+4]
		indexByID[id] = len(calls)
		calls = append(calls, QMICall{
			ID:        id,
			State:     state,
			Direction: dir,
			Type:      callType,
			Mode:      mode,
		})
	}

	if rawNums, hasNums := m.FindTLV(remoteNumType); hasNums && len(rawNums) > 0 {
		ncount := int(rawNums[0])
		off := 1
		for i := 0; i < ncount && off+3 <= len(rawNums); i++ {
			id := rawNums[off]
			// presentation_ind := rawNums[off+1]
			nlen := int(rawNums[off+2])
			off += 3
			if off+nlen > len(rawNums) {
				break
			}
			num := strings.TrimSpace(string(rawNums[off : off+nlen]))
			off += nlen
			if idx, found := indexByID[id]; found {
				calls[idx].Number = num
			}
		}
	}
	return calls, nil
}

func mapQMICallState(s uint8) string {
	switch s {
	case 0x01: // ORIGINATION
		return "dialing"
	case 0x02: // INCOMING
		return "ringing-in"
	case 0x03: // CONVERSATION
		return "active"
	case 0x04: // CC_IN_PROGRESS / ALERTING
		return "ringing-out"
	case 0x05: // ALERTING
		return "ringing-out"
	case 0x06: // HOLD
		return "held"
	case 0x07: // WAITING
		return "waiting"
	case 0x08, 0x09: // DISCONNECTING / END
		return "terminated"
	default:
		return "unknown"
	}
}

func mapQMIDirection(d uint8) string {
	switch d {
	case 0x01:
		return "outgoing"
	case 0x02:
		return "incoming"
	default:
		return ""
	}
}
