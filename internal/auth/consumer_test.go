package auth

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func makeTestJWT(claims map[string]any) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	bodyBytes, _ := json.Marshal(claims)
	body := base64.RawURLEncoding.EncodeToString(bodyBytes)
	return hdr + "." + body + ".sig"
}

func TestConsumerConfigHelpers(t *testing.T) {
	t.Setenv("M365_CONSUMER_AUTHORITY", "")
	t.Setenv("M365_CONSUMER_SCOPE", "")
	t.Setenv("M365_CONSUMER_AUTHORIZE_ENDPOINT", "")
	t.Setenv("M365_CONSUMER_TOKEN_ENDPOINT", "")

	if !IsConsumerTenant(ConsumerMSATenantID) || !IsConsumerTenant(ConsumerChatTenantID) {
		t.Fatal("expected both MSA and Chat consumer tenant IDs to be recognized")
	}
	if IsConsumerTenant("4fcdac57-de6d-45f2-86ce-2df5e1188d7e") {
		t.Fatal("work tenant should not be recognized as consumer")
	}
	if !strings.Contains(ConsumerAuthorizeEndpoint(), ConsumerMSATenantID) {
		t.Fatalf("unexpected ConsumerAuthorizeEndpoint: %s", ConsumerAuthorizeEndpoint())
	}
	if !strings.Contains(ConsumerTokenEndpoint(), ConsumerMSATenantID) {
		t.Fatalf("unexpected ConsumerTokenEndpoint: %s", ConsumerTokenEndpoint())
	}
	if !strings.Contains(ConsumerScope(), "/sydney/v2/.default") {
		t.Fatalf("unexpected ConsumerScope: %s", ConsumerScope())
	}
}

func TestExchangeCodeWithOptionsConsumerIDTokenFallback(t *testing.T) {
	idTok := makeTestJWT(map[string]any{
		"oid":                "00000000-0000-0000-1111-222233334444",
		"tid":                ConsumerMSATenantID,
		"preferred_username": "alice@outlook.com",
		"name":               "Alice Personal",
	})
	var gotClientID, gotScope string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotClientID = r.Form.Get("client_id")
		gotScope = r.Form.Get("scope")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "opaque-msa-access-token",
			"refresh_token": "opaque-msa-refresh-token",
			"id_token":      idTok,
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	tok, err := ExchangeCodeWithOptions("auth-code", "pkce-verifier", DefaultClientID, DefaultRedirectURI, ConsumerScopeDefault, srv.URL)
	if err != nil {
		t.Fatalf("ExchangeCodeWithOptions failed: %v", err)
	}
	if gotClientID != DefaultClientID || gotScope != ConsumerScopeDefault {
		t.Fatalf("unexpected form values client_id=%q scope=%q", gotClientID, gotScope)
	}
	if tok.AccountType != "consumer" {
		t.Fatalf("AccountType = %q, want consumer", tok.AccountType)
	}
	if tok.TenantID != ConsumerChatTenantID {
		t.Fatalf("TenantID = %q, want %q", tok.TenantID, ConsumerChatTenantID)
	}
	if tok.HomeOID != "00000000-0000-0000-1111-222233334444" {
		t.Fatalf("HomeOID = %q", tok.HomeOID)
	}
	if tok.Email != "alice@outlook.com" || tok.DisplayName != "Alice Personal" {
		t.Fatalf("unexpected identity email=%q name=%q", tok.Email, tok.DisplayName)
	}
}

func TestRefreshWithOptionsConsumer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != "refresh_token" {
			t.Errorf("grant_type = %q, want refresh_token", r.Form.Get("grant_type"))
		}
		if r.Form.Get("scope") != ConsumerScopeDefault {
			t.Errorf("scope = %q, want %q", r.Form.Get("scope"), ConsumerScopeDefault)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "new-opaque-access",
			"refresh_token": "new-opaque-refresh",
			"expires_in":    7200,
		})
	}))
	defer srv.Close()

	tok, err := RefreshWithOptions("old-rt", DefaultClientID, ConsumerScopeDefault, srv.URL, "oid-1", ConsumerMSATenantID)
	if err != nil {
		t.Fatalf("RefreshWithOptions failed: %v", err)
	}
	if tok.AccountType != "consumer" || tok.TenantID != ConsumerChatTenantID {
		t.Fatalf("unexpected accountType=%q tenantID=%q", tok.AccountType, tok.TenantID)
	}
	if tok.AccessToken != "new-opaque-access" || tok.RefreshToken != "new-opaque-refresh" {
		t.Fatalf("unexpected refreshed tokens")
	}
}

func TestStoreUpsertConsumerUsesDefaultClientID(t *testing.T) {
	t.Setenv("M365_BROWSER_CLIENT_ID", "custom-work-client-id")
	store, err := OpenStore(filepath.Join(t.TempDir(), "accounts.json"))
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}
	acc, err := store.Upsert(TokenSet{
		AccessToken:  "at",
		RefreshToken: "rt",
		Email:        "bob@outlook.com",
		HomeOID:      "oid-bob",
		TenantID:     ConsumerChatTenantID,
		AccountType:  "consumer",
	})
	if err != nil {
		t.Fatalf("Upsert failed: %v", err)
	}
	if acc.AccountType != "consumer" {
		t.Fatalf("AccountType = %q, want consumer", acc.AccountType)
	}
	if acc.ClientID != DefaultClientID {
		t.Fatalf("ClientID = %q, want %q", acc.ClientID, DefaultClientID)
	}
}

func TestStoreKeepsWorkAndConsumerWithSameEmailSeparate(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	work, err := store.Upsert(TokenSet{HomeOID: "work-oid", TenantID: "work-tenant", Email: "same@example.test", RefreshToken: "work-refresh"})
	if err != nil {
		t.Fatal(err)
	}
	personal, err := store.Upsert(TokenSet{HomeOID: "personal-oid", TenantID: ConsumerMSATenantID, Email: work.Email})
	if err != nil {
		t.Fatal(err)
	}
	if personal.RefreshToken != "" || personal.AccountType != "consumer" || len(store.List()) != 2 {
		t.Fatalf("personal account incorrectly merged: %+v", personal)
	}
	unchanged, ok := store.Get(work.ID)
	if !ok || unchanged.RefreshToken != "work-refresh" {
		t.Fatal("work account was overwritten")
	}
	if _, err := store.Upsert(TokenSet{HomeOID: work.ID, TenantID: ConsumerMSATenantID}); err == nil {
		t.Fatal("cross-type ID collision must be rejected")
	}
}

func TestRefreshConsumerRejectsHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"access_token":"not-a-success"}`))
	}))
	defer srv.Close()
	t.Setenv("M365_CONSUMER_TOKEN_ENDPOINT", srv.URL)
	if _, err := RefreshConsumer("rt", "anchor", "oid"); err == nil {
		t.Fatal("non-2xx token endpoint response must fail")
	}
}
