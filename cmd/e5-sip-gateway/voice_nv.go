package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/kanoqwq/zte_sdx7x-sip-gateway/internal/sdx7x"
	"io"
	"os"
	"os/exec"
	"time"
)

func voiceNVNative() error {
	var req sdx7x.VoiceNVRequest
	d := json.NewDecoder(io.LimitReader(os.Stdin, 16384))
	d.DisallowUnknownFields()
	if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": false, "error": "invalid_nv_request"})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, _ := sdx7x.VoiceNVIO(ctx, req)
	return json.NewEncoder(os.Stdout).Encode(result)
}
func voiceNVController(action string, request []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/ucode", "/usr/share/e5-sip/nv/control.uc", action)
	cmd.Stdin = bytes.NewReader(request)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// The panel can preview/confirm a scoped restore before the normal APK removal
// transaction. A conflict leaves the plugin installed so the user can continue.
func voiceNVRemove(request []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/ucode", "/usr/share/e5-sip/nv/control.uc", "uninstall")
	cmd.Stdin = bytes.NewReader(request)
	cmd.Stderr = os.Stderr
	raw, err := cmd.Output()
	var result map[string]any
	if err != nil || json.Unmarshal(raw, &result) != nil {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": false, "error": "nv_controller_failed"})
	}
	if result["ok"] != true {
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	remove := exec.CommandContext(ctx, "/usr/bin/apk", "del", "zte-sdx7x-sip-gateway")
	if _, err = remove.CombinedOutput(); err != nil {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": false, "error": "nv_uninstall_failed"})
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": true, "uninstalled": true})
}

// rpcd authenticates exec-plugin calls before appending this reserved transport
// field. Keep it out of the strict ucode business schema; retain unknown fields
// so malformed user requests are still rejected.
func voiceNVRPCRequest(raw json.RawMessage) (json.RawMessage, error) {
	var params map[string]json.RawMessage
	if json.Unmarshal(raw, &params) != nil || params == nil {
		return nil, errors.New("invalid_request")
	}
	delete(params, "ubus_rpc_session")
	return json.Marshal(params)
}
