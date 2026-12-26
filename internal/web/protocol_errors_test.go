package web

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAnthropicErrorEnvelope(t *testing.T) {
	rr := httptest.NewRecorder()
	writeAnthropicError(rr, 400, "invalid_request_error", "bad json")
	var v map[string]any
	if json.Unmarshal(rr.Body.Bytes(), &v) != nil || v["type"] != "error" {
		t.Fatalf("body=%s", rr.Body.String())
	}
	e, _ := v["error"].(map[string]any)
	if e["type"] != "invalid_request_error" || e["message"] != "bad json" {
		t.Fatalf("body=%s", rr.Body.String())
	}
	if !strings.HasPrefix(rr.Header().Get("Content-Type"), "application/json") {
		t.Fatal("missing json content type")
	}
}
func TestAnthropicEntitlementUsesPermissionError(t *testing.T) {
	rr := httptest.NewRecorder()
	raw := []byte(`{"error":{"message":"model \"gpt-5.5\": requires a Premium license","code":"model_not_entitled"}}`)
	writeAnthropicUpstreamError(rr, 403, raw)

	var v struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if v.Error.Type != "permission_error" {
		t.Fatalf("type = %q, want permission_error (body %s)", v.Error.Type, rr.Body.String())
	}
	if v.Error.Code != modelNotEntitledCode {
		t.Fatalf("code = %q, want %q", v.Error.Code, modelNotEntitledCode)
	}
	if !strings.Contains(v.Error.Message, `model "gpt-5.5"`) {
		t.Fatalf("message lost model name: %q", v.Error.Message)
	}
}

func TestOpenAIErrorEnvelopeAndExtraction(t *testing.T) {
	rr := httptest.NewRecorder()
	writeResponsesError(rr, 409, "tool_round_limit", "limit reached")
	if got := errorMessage(rr.Body.Bytes(), "fallback"); got != "limit reached" {
		t.Fatalf("message=%q", got)
	}
}
func TestMaxToolRoundsConfig(t *testing.T) {
	t.Setenv("M365_MAX_TOOL_ROUNDS", "7")
	if maxToolRounds() != 7 {
		t.Fatal("configured limit ignored")
	}
	t.Setenv("M365_MAX_TOOL_ROUNDS", "9999")
	if maxToolRounds() != 32 {
		t.Fatal("invalid limit accepted")
	}
}
