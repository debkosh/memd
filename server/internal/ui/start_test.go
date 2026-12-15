package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/debkosh/memd/server/internal/account"
	"github.com/debkosh/memd/server/internal/doctrine"
	"github.com/debkosh/memd/server/internal/feature"
	"github.com/debkosh/memd/server/internal/mcp"
	"github.com/debkosh/memd/server/internal/registry"
)

// A new user's whole first run: a memory made once, an agent connecting, and
// what it saves showing up. How far they are outlives a restart.
func TestStart(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	accounts := openTestAccountStore(t)
	ada, err := accounts.CreateLocalUser(ctx, account.CreateUserInput{Username: "ada", Password: "correct horse battery staple"})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := accounts.CreateSuperAdmin(ctx, "admin", "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	var mux *http.ServeMux
	var handler *Handler
	serve := func() {
		reg, err := registry.NewAccountBacked(ctx, accounts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reg.Close() })
		mux = http.NewServeMux()
		handler = New(reg, accounts, "http://127.0.0.1:7878", newTestAuth(t, accounts), nil)
		handler.Mount(mux)
		mcp.New(reg, doctrine.NewLive(), feature.Builtins(), "memd", "test").Mount(mux, "/mcp/")
	}
	serve()
	start := func(user account.User, method string) (startView, int) {
		t.Helper()
		req := httptest.NewRequest(method, "/api/start", nil)
		addSession(t, handler, req, user)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var v startView
		_ = json.Unmarshal(rec.Body.Bytes(), &v)
		return v, rec.Code
	}

	if v, _ := start(ada, http.MethodGet); v.URL != "" {
		t.Fatalf("looking made a memory: %+v", v)
	}
	v, _ := start(ada, http.MethodPost)
	if v.DirectoryName != "personal" || !v.Hosted || v.URL == "" || v.Connected || v.Saved != nil {
		t.Fatalf("new user: %+v", v)
	}
	if again, _ := start(ada, http.MethodPost); again != v {
		t.Fatalf("a second visit changed it: %+v", again)
	}
	if _, code := start(admin, http.MethodPost); code != http.StatusForbidden {
		t.Fatalf("super admin: %d", code)
	}

	call := func(body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, strings.TrimPrefix(v.URL, "http://127.0.0.1:7878"), strings.NewReader(body)))
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"isError":true`) {
			t.Fatalf("mcp: %d %s", rec.Code, rec.Body.String())
		}
	}
	call(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	serve()
	if v, _ := start(ada, http.MethodGet); !v.Connected || v.Saved != nil {
		t.Fatalf("after connecting and a restart: %+v", v)
	}
	call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_write","arguments":{"directory_id":"` + v.DirectoryID + `","path":"memory/preferences.md","content":"# Preferences\n\n- Likes short answers.\n\nBack to [index](../MEMORY.md).\n"}}}`)
	if v, _ := start(ada, http.MethodGet); v.Saved == nil || *v.Saved != (saved{"memory/preferences.md", "Likes short answers."}) {
		t.Fatalf("after saving: %+v", v.Saved)
	}
}
