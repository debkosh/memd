package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/debkosh/memd/server/internal/account"
	"github.com/debkosh/memd/server/internal/config"
	"github.com/debkosh/memd/server/internal/logs"
	"github.com/debkosh/memd/server/internal/registry"
	"github.com/debkosh/signin"
)

func TestLogsAPIIsNotCached(t *testing.T) {
	reg := registry.NewEphemeral()
	t.Cleanup(func() { _ = reg.Close() })
	accounts := openTestAccountStore(t)
	admin, err := accounts.CreateSuperAdmin(context.Background(), "admin", "correct horse battery staple")
	if err != nil {
		t.Fatalf("CreateSuperAdmin: %v", err)
	}
	mux := http.NewServeMux()
	handler := New(reg, accounts, "http://127.0.0.1:7878", newTestAuth(t, accounts), nil)
	handler.Mount(mux)

	logs.Info("activity polling regression marker")
	req := httptest.NewRequest(http.MethodGet, "/api/logs?since=-1", nil)
	recForCookie := httptest.NewRecorder()
	if err := handler.auth.Issue(recForCookie, req, signin.Session{UserID: admin.ID, Username: admin.Username, SuperAdmin: admin.SuperAdmin}); err != nil {
		t.Fatalf("Issue session: %v", err)
	}
	for _, cookie := range recForCookie.Result().Cookies() {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if got := rec.Header().Get("Pragma"); got != "no-cache" {
		t.Fatalf("Pragma = %q, want no-cache", got)
	}
	if !strings.Contains(rec.Body.String(), "activity polling regression marker") {
		t.Fatalf("logs response missing marker: %s", rec.Body.String())
	}
}

func TestLoginAndAdminListsUsers(t *testing.T) {
	accounts := openTestAccountStore(t)
	admin, err := accounts.CreateSuperAdmin(context.Background(), "admin", "correct horse battery staple")
	if err != nil {
		t.Fatalf("CreateSuperAdmin: %v", err)
	}
	mux, _ := newTestUI(t, accounts)

	loginRec := httptest.NewRecorder()
	loginBody := bytes.NewBufferString(`{"username":"admin","password":"correct horse battery staple"}`)
	mux.ServeHTTP(loginRec, httptest.NewRequest(http.MethodPost, "/api/auth/login", loginBody))
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login status = %d, body=%s", loginRec.Code, loginRec.Body.String())
	}
	if len(loginRec.Result().Cookies()) == 0 {
		t.Fatalf("login did not set a session cookie for %s", admin.Username)
	}

	send := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		for _, cookie := range loginRec.Result().Cookies() {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := send(http.MethodGet, "/api/admin/users", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"username":"admin"`) {
		t.Fatalf("list users: %d %s", rec.Code, rec.Body.String())
	}
	// Users are made and passwords set with "memd user" only.
	if rec := send(http.MethodPost, "/api/admin/users", `{"username":"friend","password":"friend-pass"}`); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("create user: %d", rec.Code)
	}
	if rec := send(http.MethodPost, "/api/admin/users/"+admin.ID+"/password", `{"password":"another password"}`); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("set password: %d", rec.Code)
	}
}

func TestAdminUsersRejectsRegularUser(t *testing.T) {
	accounts := openTestAccountStore(t)
	if _, err := accounts.CreateSuperAdmin(context.Background(), "admin", "correct horse battery staple"); err != nil {
		t.Fatalf("CreateSuperAdmin: %v", err)
	}
	regular, err := accounts.CreateLocalUser(context.Background(), account.CreateUserInput{Username: "friend", Password: "friend-pass"})
	if err != nil {
		t.Fatalf("CreateLocalUser: %v", err)
	}
	mux, handler := newTestUI(t, accounts)

	req := httptest.NewRequest(http.MethodGet, "/api/admin/users", nil)
	recForCookie := httptest.NewRecorder()
	if err := handler.auth.Issue(recForCookie, req, signin.Session{UserID: regular.ID, Username: regular.Username, SuperAdmin: regular.SuperAdmin}); err != nil {
		t.Fatalf("Issue session: %v", err)
	}
	for _, cookie := range recForCookie.Result().Cookies() {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
}

func TestUserDataAPIRejectsSuperAdmin(t *testing.T) {
	accounts := openTestAccountStore(t)
	admin, err := accounts.CreateSuperAdmin(context.Background(), "admin", "correct horse battery staple")
	if err != nil {
		t.Fatalf("CreateSuperAdmin: %v", err)
	}
	mux, handler := newTestUI(t, accounts)

	req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	recForCookie := httptest.NewRecorder()
	if err := handler.auth.Issue(recForCookie, req, signin.Session{UserID: admin.ID, Username: admin.Username, SuperAdmin: admin.SuperAdmin}); err != nil {
		t.Fatalf("Issue session: %v", err)
	}
	for _, cookie := range recForCookie.Result().Cookies() {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
}

func TestTeamsAPIRegularUserCreatesTeamAndSuperAdminRejected(t *testing.T) {
	accounts := openTestAccountStore(t)
	admin, err := accounts.CreateSuperAdmin(context.Background(), "admin", "correct horse battery staple")
	if err != nil {
		t.Fatalf("CreateSuperAdmin: %v", err)
	}
	regular, err := accounts.CreateLocalUser(context.Background(), account.CreateUserInput{Username: "friend", Password: "friend-pass"})
	if err != nil {
		t.Fatalf("CreateLocalUser: %v", err)
	}
	mux, handler := newTestUI(t, accounts)

	adminReq := httptest.NewRequest(http.MethodPost, "/api/teams", bytes.NewBufferString(`{"name":"Admin Team"}`))
	addSession(t, handler, adminReq, admin)
	adminRec := httptest.NewRecorder()
	mux.ServeHTTP(adminRec, adminReq)
	if adminRec.Code != http.StatusForbidden {
		t.Fatalf("super admin create status = %d, body=%s", adminRec.Code, adminRec.Body.String())
	}

	req := httptest.NewRequest(http.MethodPost, "/api/teams", bytes.NewBufferString(`{"name":"Family Memory"}`))
	addSession(t, handler, req, regular)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("regular create status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Team struct {
			ID   string `json:"id"`
			Role string `json:"role"`
		} `json:"team"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("create response JSON: %v", err)
	}
	if body.Team.ID == "" || body.Team.Role != account.RoleOwner {
		t.Fatalf("created team = %+v, want owner role", body.Team)
	}
}

func TestTeamInviteAPIAcceptsValidInvite(t *testing.T) {
	accounts := openTestAccountStore(t)
	owner, err := accounts.CreateLocalUser(context.Background(), account.CreateUserInput{Username: "owner", Password: "owner-pass"})
	if err != nil {
		t.Fatalf("CreateLocalUser owner: %v", err)
	}
	member, err := accounts.CreateLocalUser(context.Background(), account.CreateUserInput{Username: "member", Password: "member-pass"})
	if err != nil {
		t.Fatalf("CreateLocalUser member: %v", err)
	}
	team, err := accounts.CreateTeam(context.Background(), account.CreateTeamInput{Name: "Family", OwnerUserID: owner.ID})
	if err != nil {
		t.Fatalf("CreateTeam: %v", err)
	}
	mux, handler := newTestUI(t, accounts)

	createReq := httptest.NewRequest(http.MethodPost, "/api/teams/"+team.ID+"/invites", bytes.NewBufferString(`{"role":"member","max_uses":1}`))
	addSession(t, handler, createReq, owner)
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create invite status = %d, body=%s", createRec.Code, createRec.Body.String())
	}
	var createBody struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &createBody); err != nil {
		t.Fatalf("create invite JSON: %v", err)
	}
	if createBody.Token == "" {
		t.Fatalf("create invite response missing token: %s", createRec.Body.String())
	}

	previewRec := httptest.NewRecorder()
	mux.ServeHTTP(previewRec, httptest.NewRequest(http.MethodGet, "/api/team-invites/"+createBody.Token, nil))
	if previewRec.Code != http.StatusOK {
		t.Fatalf("preview status = %d, body=%s", previewRec.Code, previewRec.Body.String())
	}

	acceptReq := httptest.NewRequest(http.MethodPost, "/api/team-invites/"+createBody.Token+"/accept", nil)
	addSession(t, handler, acceptReq, member)
	acceptRec := httptest.NewRecorder()
	mux.ServeHTTP(acceptRec, acceptReq)
	if acceptRec.Code != http.StatusOK {
		t.Fatalf("accept status = %d, body=%s", acceptRec.Code, acceptRec.Body.String())
	}
	role, err := accounts.UserTeamRole(context.Background(), team.ID, member.ID)
	if err != nil {
		t.Fatalf("UserTeamRole: %v", err)
	}
	if role != account.RoleMember {
		t.Fatalf("role = %q, want member", role)
	}
}

func TestSessionAPIReportsAnonymous(t *testing.T) {
	accounts := openTestAccountStore(t)
	mux, _ := newTestUI(t, accounts)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/session", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		User any `json:"user"`
		Auth struct {
			OIDCEnabled bool `json:"oidc_enabled"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("session response is not JSON: %v", err)
	}
	if body.User != nil {
		t.Fatalf("expected anonymous session, got user=%v", body.User)
	}
	if body.Auth.OIDCEnabled {
		t.Fatalf("expected oidc disabled in test")
	}
}

func TestNormalizeGitDirectoryAuthStripsInlineCredentials(t *testing.T) {
	g := &config.Git{RemoteURL: "https://ada:secret-token@example.com/acme/memory.git"}
	normalizeGitDirectoryAuth(g)
	if g.RemoteURL != "https://example.com/acme/memory.git" {
		t.Fatalf("remote URL = %q", g.RemoteURL)
	}
	if g.AuthUsername != "ada" || g.AuthToken != "secret-token" {
		t.Fatalf("auth = %q/%q", g.AuthUsername, g.AuthToken)
	}
}

// The app shells must revalidate (no-cache) so a deploy's new asset hashes
// are picked up immediately, while content-hashed bundles are served immutable.
func TestUIServesAppsWithCaching(t *testing.T) {
	accounts := openTestAccountStore(t)
	mux, _ := newTestUI(t, accounts)

	// Any path under an app's prefix serves the app shell HTML, no-cache.
	for _, target := range []string{"/", "/directories", "/admin", "/admin/users"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", target, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
			t.Fatalf("%s Cache-Control = %q, want no-cache", target, got)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("%s Content-Type = %q, want text/html", target, ct)
		}
	}

	// A content-hashed bundle (discovered from the embedded build) is immutable.
	entries, err := fs.ReadDir(distFS, "dist/dashboard/assets")
	if err != nil {
		t.Fatalf("read embedded dashboard assets: %v (was the web UI built?)", err)
	}
	if len(entries) == 0 {
		t.Fatal("no embedded dashboard assets (run build/build.sh)")
	}
	asset := "/assets/" + entries[0].Name()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, asset, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s status = %d", asset, rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Fatalf("%s Cache-Control = %q, want immutable", asset, got)
	}
}

// Addresses that moved out of memd lead to the sites that have them now.
func TestUIMovedPages(t *testing.T) {
	mux, _ := newTestUI(t, openTestAccountStore(t))
	for target, want := range map[string]string{
		"/synckosh": "https://synckosh.debkosh.com/", "/synckosh/": "https://synckosh.debkosh.com/", "/rc": "https://termulaa.debkosh.com/",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != want {
			t.Errorf("%s: %d to %q, want %s", target, rec.Code, rec.Header().Get("Location"), want)
		}
	}
}

func openTestAccountStore(t *testing.T) *account.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "memd.db")
	store, err := account.Open(context.Background(), account.DBConfig{
		Driver:     "sqlite",
		DSN:        "file:" + path,
		Source:     "test",
		SQLitePath: path,
	})
	if err != nil {
		t.Fatalf("account.Open: %v", err)
	}
	if err := store.Init(context.Background()); err != nil {
		t.Fatalf("account.Init: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func newTestUI(t *testing.T, accounts *account.Store) (*http.ServeMux, *Handler) {
	t.Helper()
	reg := registry.NewEphemeral()
	t.Cleanup(func() { _ = reg.Close() })
	mux := http.NewServeMux()
	handler := New(reg, accounts, "http://127.0.0.1:7878", newTestAuth(t, accounts), nil)
	handler.Mount(mux)
	return mux, handler
}

func addSession(t *testing.T, handler *Handler, req *http.Request, user account.User) {
	t.Helper()
	rec := httptest.NewRecorder()
	if err := handler.auth.Issue(rec, req, signin.Session{UserID: user.ID, Username: user.Username, SuperAdmin: user.SuperAdmin}); err != nil {
		t.Fatalf("Issue session: %v", err)
	}
	for _, cookie := range rec.Result().Cookies() {
		req.AddCookie(cookie)
	}
}

func newTestAuth(t *testing.T, accounts *account.Store) *signin.Handler {
	t.Helper()
	auth, err := signin.New(signin.Config{Name: "memd", Users: accounts.Users, Secret: "test-secret-key"})
	if err != nil {
		t.Fatal(err)
	}
	return auth
}
