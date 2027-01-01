package web

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"
)

func TestAccountHealthModelDenials(t *testing.T) {
	h := newAccountHealth()
	h.MarkModelNotEntitled("acc1", "Gpt_6_Reasoning")
	if !h.IsModelDenied("acc1", "gpt_6_reasoning") {
		t.Fatal("expected case-insensitive denial")
	}
	if h.IsModelDenied("acc2", "gpt_6_reasoning") {
		t.Fatal("denial should be scoped per account")
	}
	h.ClearModelNotEntitled("acc1", "GPT_6_REASONING")
	if h.IsModelDenied("acc1", "Gpt_6_Reasoning") {
		t.Fatal("expected denial to be cleared")
	}
	h.MarkModelNotEntitled("acc1", "Claude_Opus")
	h.MarkModelNotEntitled("acc1", "Gpt_63_Astra_Reasoning")
	h.ClearAccountModelDenials("acc1")
	if h.IsModelDenied("acc1", "Claude_Opus") || h.IsModelDenied("acc1", "Gpt_63_Astra_Reasoning") {
		t.Fatal("expected all denials for acc1 to be cleared")
	}
}

func modelFailoverTestServer(t *testing.T) (*Server, auth.AccountToken, auth.AccountToken) {
	t.Helper()
	store, err := auth.OpenStore(filepath.Join(t.TempDir(), "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	add := func(id string) auth.AccountToken {
		acc, err := store.Upsert(auth.TokenSet{HomeOID: id, TenantID: "tenant", AccessToken: "test-" + id, ExpiresAt: time.Now().Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		return acc
	}
	first, second := add("first"), add("second")
	return &Server{tokens: store, accountPool: newAccountHealth()}, first, second
}

func TestModelFailoverReturnsActualOwner(t *testing.T) {
	s, first, second := modelFailoverTestServer(t)
	req := chathub.Request{Tone: "test-model", LicenseType: "Starter", Scenario: "test"}
	calls := 0
	attempt := func(_ context.Context, acc auth.AccountToken) (chathub.Result, error) {
		calls++
		if acc.ID == first.ID {
			s.recordModelDenial(acc.ID, req, chathub.ErrModelNotEntitled)
			return chathub.Result{}, chathub.ErrModelNotEntitled
		}
		return chathub.Result{Text: acc.AccessToken}, nil
	}
	owner, res, err := s.chatWithModelFailover(context.Background(), first, req, true, func() bool { return true }, attempt)
	if err != nil || owner.ID != second.ID || res.Text != second.AccessToken || calls != 2 {
		t.Fatalf("incorrect failover owner=%s res=%q err=%v calls=%d", owner.ID, res.Text, err, calls)
	}
	calls = 0
	owner, _, err = s.chatWithModelFailover(context.Background(), first, req, true, func() bool { return true }, attempt)
	if err != nil || owner.ID != second.ID || calls != 1 {
		t.Fatalf("cached denial not skipped: owner=%s err=%v calls=%d", owner.ID, err, calls)
	}
	if !s.accountPool.Available(first.ID) {
		t.Fatal("model denial must not disable the account")
	}
	other := req
	other.Scenario = "other"
	if s.accountPool.IsModelDenied(first.ID, modelRequestScope(other)) {
		t.Fatal("denial leaked to another scenario")
	}
}

func TestModelFailoverNeverSwitchesBoundOrCommitted(t *testing.T) {
	for _, tc := range []struct {
		name string
		req chathub.Request
		eligible bool
		canRetry bool
	}{
		{"explicit-account", chathub.Request{Tone: "test"}, false, true},
		{"conversation", chathub.Request{Tone: "test", ConversationID: "c"}, true, true},
		{"session", chathub.Request{Tone: "test", SessionID: "s"}, true, true},
		{"attachment", chathub.Request{Tone: "test", Attachments: []chathub.Attachment{{}}}, true, true},
		{"federated", chathub.Request{Tone: "test", ConnectedFederatedIDs: []string{"id"}}, true, true},
		{"committed", chathub.Request{Tone: "test"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, first, _ := modelFailoverTestServer(t)
			calls := 0
			owner, _, err := s.chatWithModelFailover(context.Background(), first, tc.req, tc.eligible, func() bool { return tc.canRetry }, func(_ context.Context, a auth.AccountToken) (chathub.Result, error) {
				calls++
				return chathub.Result{}, chathub.ErrModelNotEntitled
			})
			if owner.ID != first.ID || calls != 1 || !errors.Is(err, chathub.ErrModelNotEntitled) {
				t.Fatalf("unexpected cross-account retry owner=%s calls=%d err=%v", owner.ID, calls, err)
			}
		})
	}
}

func TestModelDenialExhaustionPreservesError(t *testing.T) {
	s, first, _ := modelFailoverTestServer(t)
	req := chathub.Request{Tone: "test"}
	calls := 0
	_, _, err := s.chatWithModelFailover(context.Background(), first, req, true, func() bool { return true }, func(_ context.Context, a auth.AccountToken) (chathub.Result, error) {
		calls++
		return chathub.Result{}, chathub.ErrModelNotEntitled
	})
	if calls != 2 || !errors.Is(err, chathub.ErrModelNotEntitled) || isThrottledForFailover(err) {
		t.Fatalf("exhaustion misclassified calls=%d err=%v", calls, err)
	}
}
