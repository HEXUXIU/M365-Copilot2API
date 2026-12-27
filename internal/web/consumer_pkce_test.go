package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"m365-copilot2api/internal/auth"
)

func TestStartPKCEAccountTypes(t *testing.T) {
	t.Setenv("M365_BROWSER_REDIRECT_URI", auth.DefaultRedirectURI)
	t.Setenv("M365_REDIRECT_URI", auth.DefaultRedirectURI)
	t.Setenv("M365_CONSUMER_AUTHORIZE_ENDPOINT", "")
	t.Setenv("M365_CONSUMER_SCOPE", "")

	s := &Server{pkce: map[string]pendingPKCE{}}

	t.Run("consumer", func(t *testing.T) {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/auth/start?account_type=consumer", nil)
		s.startPKCE(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
		}
		var resp struct {
			AccountType string `json:"accountType"`
			State       string `json:"state"`
			URL         string `json:"url"`
		}
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatal(err)
		}
		if resp.AccountType != "consumer" {
			t.Fatalf("accountType = %q, want consumer", resp.AccountType)
		}
		u, err := url.Parse(resp.URL)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(u.Path, auth.ConsumerMSATenantID) {
			t.Fatalf("authorize path = %q, want tenant %s", u.Path, auth.ConsumerMSATenantID)
		}
		if u.Query().Get("client_id") != auth.DefaultClientID {
			t.Fatalf("client_id = %q, want %s", u.Query().Get("client_id"), auth.DefaultClientID)
		}
		if !strings.Contains(u.Query().Get("scope"), "/sydney/v2/.default") {
			t.Fatalf("scope = %q, want /sydney/v2/.default", u.Query().Get("scope"))
		}
		p := s.pkce[resp.State]
		if p.AccountType != "consumer" || p.TokenEndpoint != auth.ConsumerTokenEndpoint() {
			t.Fatalf("unexpected pending PKCE: %+v", p)
		}
	})

	t.Run("invalid", func(t *testing.T) {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/auth/start?account_type=unknown", nil)
		s.startPKCE(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rr.Code)
		}
	})
}
