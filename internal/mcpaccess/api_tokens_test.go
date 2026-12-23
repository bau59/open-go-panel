package mcpaccess

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bau59/open-go-panel/internal/state"
)

func TestAPITokenLifecycle(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "panel.db")
	db, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	insertApp(t, db, 1, "first", "2026-11-25T01:00:00Z")
	insertApp(t, db, 2, "second", "2026-11-25T01:00:01Z")
	s := New(db)
	a, oauthID, oauth := grant(t, s, 1)
	b, err := s.Enable(ctx, 2, "https://mcp.example.test")
	if err != nil {
		t.Fatal(err)
	}
	one, raw, err := s.CreateAPIToken(ctx, 1, "Claude", "user", 0)
	if err != nil {
		t.Fatal(err)
	}
	two, raw2, err := s.CreateAPIToken(ctx, 1, "Codex", "root", time.Now().Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if raw == raw2 || !strings.HasPrefix(raw, apiTokenPrefix) {
		t.Fatal("invalid token generation")
	}
	var stored string
	if err := db.DB().QueryRow("SELECT token_hash FROM mcp_api_tokens WHERE token_id=?", one.ID).Scan(&stored); err != nil || stored != hash(raw) || stored == raw {
		t.Fatal("token not hashed", err)
	}
	c, err := s.Authenticate(ctx, a.ID, a.Resource, raw)
	if err != nil || c.TerminalMode() != "user" || c.ClientID == oauthID {
		t.Fatal("API user auth failed", err)
	}
	elevated, err := s.Authenticate(ctx, a.ID, a.Resource, raw2)
	if err != nil || elevated.TerminalMode() != "root" || elevated.ClientID == c.ClientID {
		t.Fatal("independent terminal policy failed", err)
	}
	if _, err := s.Authenticate(ctx, b.ID, b.Resource, raw); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("cross-project token accepted")
	}
	if _, err := s.Authenticate(ctx, a.ID, b.Resource, raw); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("wrong resource accepted")
	}
	if _, err := s.Authenticate(ctx, a.ID, a.Resource, raw+"x"); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("invalid token accepted")
	}
	if _, err := s.Authenticate(ctx, a.ID, a.Resource, oauth.AccessToken); err != nil {
		t.Fatal("OAuth broken", err)
	}
	if err := s.RecordSuccess(ctx, c); err != nil {
		t.Fatal(err)
	}
	tokens, err := s.ListAPITokens(ctx, 1)
	if err != nil || len(tokens) != 2 {
		t.Fatal("token listing", err)
	}
	for _, token := range tokens {
		if token.ID == one.ID && token.LastSuccessAt == 0 {
			t.Fatal("last use was not recorded")
		}
	}
	m := NewTerminalManager(db)
	m.sessions["one"] = &terminalSession{conn: c, info: TerminalInfo{ID: "one"}}
	if _, err := m.get(elevated, "one"); err == nil {
		t.Fatal("other API token accessed session")
	}
	if _, err := s.SetTerminalMode(ctx, 1, "sudo"); err != nil {
		t.Fatal(err)
	}
	if active, err := s.activeTerminalCredential(ctx, c); err != nil || !active {
		t.Fatal("OAuth change affected API session", err)
	}
	if _, err := s.Authenticate(ctx, a.ID, a.Resource, oauth.AccessToken); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("old OAuth token still valid")
	}
	if _, err := s.RevokeAPIToken(ctx, 2, one.ID); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("cross-project revoke accepted")
	}
	revoked, err := s.RevokeAPIToken(ctx, 1, one.ID)
	if err != nil || revoked.TerminalPolicy != c.TerminalPolicy || revoked.TerminalPolicy == elevated.TerminalPolicy {
		t.Fatal("incorrect revoke scope", err)
	}
	if _, err := s.Authenticate(ctx, a.ID, a.Resource, raw); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("revoked token accepted")
	}
	if active, err := s.activeTerminalCredential(ctx, c); err != nil || active {
		t.Fatal("revoked session still active", err)
	}
	if active, err := s.activeTerminalCredential(ctx, elevated); err != nil || !active {
		t.Fatal("other token stopped", err)
	}
	if _, err := db.DB().Exec("UPDATE mcp_api_tokens SET expires_at=? WHERE token_id=?", time.Now().Unix()-1, two.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, a.ID, a.Resource, raw2); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("expired token accepted")
	}
	if active, err := s.activeTerminalCredential(ctx, elevated); err != nil || active {
		t.Fatal("expired session active", err)
	}
	if _, _, err := s.CreateAPIToken(ctx, 1, "past", "user", time.Now().Unix()-1); err == nil {
		t.Fatal("past expiry accepted")
	}
	_, raw3, err := s.CreateAPIToken(ctx, 1, "third", "user", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Revoke(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, a.ID, a.Resource, raw3); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("disabled grant authenticated")
	}
}

func TestAPITokenMCPTransport(t *testing.T) {
	ctx := context.Background()
	db, err := state.Open(filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	insertApp(t, db, 1, "first", "2026-11-25T01:00:00Z")
	if err := db.SetSetting(DomainSetting, "mcp.example.test"); err != nil {
		t.Fatal(err)
	}
	s := New(db)
	c, err := s.Enable(ctx, 1, "https://mcp.example.test")
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := s.CreateAPIToken(ctx, 1, "test", "user", 0)
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(db, nil)
	request := func(value, method, params string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, c.Resource, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`))
		req.Header.Set("Content-Type", "application/json")
		if value != "" {
			req.Header.Set("Authorization", "Bearer "+value)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	if rec := request("", "initialize", `{"protocolVersion":"2025-11-25"}`); rec.Code != 401 || !strings.Contains(rec.Header().Get("WWW-Authenticate"), "resource_metadata") {
		t.Fatal("OAuth challenge missing")
	}
	if rec := request(token, "initialize", `{"protocolVersion":"2025-11-25"}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), "protocolVersion") {
		t.Fatal("static token initialize failed", rec.Body.String())
	}
	rec := request(token, "tools/list", `{}`)
	var payload struct {
		Result struct{ Tools []map[string]any }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || rec.Code != 200 || len(payload.Result.Tools) == 0 {
		t.Fatal("tools/list failed", err)
	}
	for _, tool := range payload.Result.Tools {
		if _, ok := tool["securitySchemes"]; ok {
			t.Fatal("OAuth metadata leaked into static client descriptor")
		}
	}
	if rec := request(token, "tools/call", `{"name":"terminal_list","arguments":{}}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), "sessions") {
		t.Fatal("static token tool call failed", rec.Body.String())
	}
}
