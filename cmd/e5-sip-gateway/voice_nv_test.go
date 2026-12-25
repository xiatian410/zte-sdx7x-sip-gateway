package main

import (
	"encoding/json"
	"testing"
)

func TestVoiceNVRPCRequestStripsOnlyAuthenticatedTransportMetadata(t *testing.T) {
	for _, raw := range []string{
		`{"enabled":false,"force":false,"confirmation":"","ubus_rpc_session":"fixture-session"}`,
		`{"force":true,"confirmation":"preview-token","ubus_rpc_session":"fixture-session","unknown":true}`,
		`{"ubus_rpc_session":"fixture-session"}`,
	} {
		normalized, err := voiceNVRPCRequest([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		var before, after map[string]json.RawMessage
		json.Unmarshal([]byte(raw), &before)
		json.Unmarshal(normalized, &after)
		if _, ok := after["ubus_rpc_session"]; ok {
			t.Fatal("transport metadata leaked into NV controller")
		}
		delete(before, "ubus_rpc_session")
		if len(before) != len(after) {
			t.Fatal("request fields lost")
		}
		for key, value := range before {
			if string(value) != string(after[key]) {
				t.Fatalf("field changed: %s", key)
			}
		}
	}
	for _, raw := range []string{`null`, `[]`, `true`, `{"enabled":false} {}`} {
		if _, err := voiceNVRPCRequest([]byte(raw)); err == nil {
			t.Fatalf("accepted malformed request: %s", raw)
		}
	}
}
