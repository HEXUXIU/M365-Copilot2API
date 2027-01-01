package chathub

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestIsConsumerRequest(t *testing.T) {
	if isConsumerRequest(Account{}, Request{}) {
		t.Fatal("empty request should not be consumer")
	}
	if !isConsumerRequest(Account{IsConsumer: true}, Request{}) {
		t.Fatal("Account.IsConsumer should be recognized")
	}
	if isConsumerRequest(Account{}, Request{LicenseType: "Free"}) {
		t.Fatal("Free license alone does not identify personal accounts")
	}
	if !isConsumerRequest(Account{}, Request{Scenario: "OfficeWebFreeConsumerCopilot"}) {
		t.Fatal("consumer scenario should be recognized")
	}
}

func extractSignalRMessage(t *testing.T, frame string) map[string]any {
	t.Helper()
	parts := strings.Split(frame, "\x1e")
	raw := strings.TrimSpace(parts[0])
	var env struct {
		Arguments []map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatalf("unmarshal frame: %v", err)
	}
	if len(env.Arguments) == 0 {
		t.Fatal("expected at least one argument")
	}
	msg, ok := env.Arguments[0]["message"].(map[string]any)
	if !ok {
		t.Fatal("missing message object")
	}
	return msg
}

func TestChatPayloadConsumerOmitsLocationInfo(t *testing.T) {
	consumerFrame := chatPayload(Request{
		Text:        "hello",
		SessionID:   "sess-1",
		LicenseType: "Free",
		Scenario:    "OfficeWebFreeConsumerCopilot",
	}, "req-1", true)
	cmsg := extractSignalRMessage(t, consumerFrame)
	if _, hasLoc := cmsg["locationInfo"]; hasLoc {
		t.Fatal("consumer payload must omit locationInfo")
	}
	ci, _ := cmsg["clientInfo"].(map[string]any)
	if ci["clientPlatform"] != "copilotcom-web" || ci["clientEntrypoint"] != "copilotcom-officeweb" {
		t.Fatalf("unexpected consumer clientInfo: %+v", ci)
	}

	workFrame := chatPayload(Request{
		Text:      "hello",
		SessionID: "sess-2",
	}, "req-2", true)
	wmsg := extractSignalRMessage(t, workFrame)
	if _, hasLoc := wmsg["locationInfo"]; !hasLoc {
		t.Fatal("work payload should include locationInfo")
	}
	wci, _ := wmsg["clientInfo"].(map[string]any)
	if wci["clientPlatform"] != "mcmcopilot-web" || wci["clientEntrypoint"] != "mcmcopilot-officeweb" {
		t.Fatalf("unexpected work clientInfo: %+v", wci)
	}
}
