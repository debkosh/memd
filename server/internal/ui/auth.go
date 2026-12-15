package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/debkosh/memd/server/internal/account"
	"github.com/debkosh/memd/server/internal/logs"
)

type sessionUser struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email,omitempty"`
	SuperAdmin  bool   `json:"super_admin"`
	// Local is true for password (non-OIDC) accounts. Such users may pick a
	// custom local directory path and use the filesystem browser.
	Local bool `json:"local"`
}

type authContextKey struct{}

// authConfig tells the front-end which sign-in options to render. Local login is
// always available as a backup for super-admin-created accounts; SSO is the
// default flow when an IdP is configured.
type authConfig struct {
	OIDCEnabled bool `json:"oidc_enabled"`
}

// uiFeatures tells the front-end which optional server features are live, so
// it can hide their sections entirely. Probing an optional route is not an
// option: disabled paths answer 404 or fall through to the SPA catch-all.
type uiFeatures struct {
	// The termulaa reverse-tunnel rendezvous (/rc/api/*), in its EFFECTIVE
	// state: available, not kill-switched, and switched on by the super
	// admin's runtime toggle. See Handler.SetRC / Handler.rcActive.
	RC bool `json:"rc"`
}

func (h *Handler) sessionAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	resp := map[string]any{
		"auth":     authConfig{OIDCEnabled: h.auth.Provider() != nil},
		"features": uiFeatures{RC: h.rcActive()},
	}
	if user, ok := h.currentUser(w, r); ok {
		resp["user"] = sessionUserFromAccount(user)
	} else {
		resp["user"] = nil
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) loginAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpErr(w, http.StatusBadRequest, err)
		return
	}
	user, err := h.accounts.AuthenticateLocal(r.Context(), body.Username, body.Password)
	if err != nil {
		httpErr(w, http.StatusUnauthorized, account.ErrInvalidCredentials)
		return
	}
	if err := h.auth.SignIn(w, r, user); err != nil {
		httpErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": sessionUserFromAccount(user)})
}

func (h *Handler) logoutAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	resp := map[string]any{"ok": true}
	// After an SSO session the browser signs out at the provider too.
	if to := h.auth.SignOut(w, r); to != "" {
		resp["logout_url"] = to
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) requireUser(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := h.currentUser(w, r)
		if !ok {
			httpErr(w, http.StatusUnauthorized, errors.New("not authenticated"))
			return
		}
		ctx := context.WithValue(r.Context(), authContextKey{}, user)
		next(w, r.WithContext(ctx))
	}
}

func (h *Handler) requireSuperAdmin(next http.HandlerFunc) http.HandlerFunc {
	return h.requireUser(func(w http.ResponseWriter, r *http.Request) {
		user := userFromContext(r.Context())
		if user == nil || !user.SuperAdmin {
			httpErr(w, http.StatusForbidden, errors.New("super admin required"))
			return
		}
		next(w, r)
	})
}

func (h *Handler) currentUser(w http.ResponseWriter, r *http.Request) (account.User, bool) {
	return h.auth.User(w, r)
}

// SessionUser resolves the memd login session for route surfaces mounted
// outside this package (currently the reverse-tunnel /rc page). It reuses the
// exact session handling of the UI's own routes — including OIDC silent
// refresh and immediate disable/role enforcement — so no second auth system
// exists.
func (h *Handler) SessionUser(w http.ResponseWriter, r *http.Request) (id, username string, ok bool) {
	user, ok := h.currentUser(w, r)
	if !ok {
		return "", "", false
	}
	return user.ID, user.Username, true
}

func userFromContext(ctx context.Context) *account.User {
	user, ok := ctx.Value(authContextKey{}).(account.User)
	if !ok {
		return nil
	}
	return &user
}

func sessionUserFromAccount(user account.User) sessionUser {
	return sessionUser{
		ID:          user.ID,
		Username:    user.Username,
		DisplayName: user.DisplayName,
		Email:       user.Email,
		SuperAdmin:  user.SuperAdmin,
		Local:       user.Issuer == "",
	}
}

func (h *Handler) adminUsersAPI(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		users, err := h.accounts.ListUsers(r.Context())
		if err != nil {
			httpErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"users": userViews(users)})
	case http.MethodPost:
		var body struct {
			Username    string `json:"username"`
			Password    string `json:"password"`
			DisplayName string `json:"display_name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpErr(w, http.StatusBadRequest, err)
			return
		}
		user, err := h.accounts.CreateLocalUser(r.Context(), account.CreateUserInput{
			Username:    body.Username,
			Password:    body.Password,
			DisplayName: body.DisplayName,
		})
		if err != nil {
			httpErr(w, statusForAccountError(err), err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"user": userView(user)})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (h *Handler) adminUserAPI(w http.ResponseWriter, r *http.Request) {
	tail := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/admin/users/"), "/")
	if tail == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	id, action, _ := strings.Cut(tail, "/")
	switch {
	case action == "" && r.Method == http.MethodPatch:
		var body struct {
			Disabled *bool `json:"disabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpErr(w, http.StatusBadRequest, err)
			return
		}
		if body.Disabled == nil {
			httpErr(w, http.StatusBadRequest, fmt.Errorf("disabled is required"))
			return
		}
		if err := h.accounts.SetUserDisabled(r.Context(), id, *body.Disabled); err != nil {
			httpErr(w, statusForAccountError(err), err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case action == "unlink-oidc" && r.Method == http.MethodPost:
		if err := h.accounts.UnlinkUserOIDC(r.Context(), id); err != nil {
			httpErr(w, statusForAccountError(err), err)
			return
		}
		logs.Info("super admin unlinked SSO identity from user id=%s", id)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case action == "password" && r.Method == http.MethodPost:
		var body struct {
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpErr(w, http.StatusBadRequest, err)
			return
		}
		if err := h.accounts.SetUserPassword(r.Context(), id, body.Password); err != nil {
			httpErr(w, statusForAccountError(err), err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (h *Handler) userDataAPI(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	if user == nil {
		httpErr(w, http.StatusUnauthorized, errors.New("not authenticated"))
		return
	}
	switch r.Method {
	case http.MethodGet:
		bundle, err := h.accounts.ExportUserData(r.Context(), user.ID)
		if err != nil {
			httpErr(w, statusForAccountError(err), err)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="memd-user-data-`+user.Username+`.json"`)
		writeJSON(w, http.StatusOK, bundle)
	case http.MethodPost:
		var bundle account.UserDataBundle
		if err := json.NewDecoder(r.Body).Decode(&bundle); err != nil {
			httpErr(w, http.StatusBadRequest, err)
			return
		}
		replace := r.URL.Query().Get("replace") == "1" || r.URL.Query().Get("replace") == "true"
		if err := h.reg.ImportUserData(user.ID, bundle, replace); err != nil {
			httpErr(w, statusForAccountError(err), err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

type userViewData struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Disabled    bool   `json:"disabled"`
	SuperAdmin  bool   `json:"super_admin"`
	CreatedAt   string `json:"created_at"`
	LastLoginAt string `json:"last_login_at,omitempty"`
	// SSO identity, for admin display and the unlink action.
	SSOLinked bool   `json:"sso_linked"`
	SSOOrphan bool   `json:"sso_orphan,omitempty"` // has an issuer but no provider slot
	Issuer    string `json:"issuer,omitempty"`
}

func userViews(users []account.User) []userViewData {
	out := make([]userViewData, 0, len(users))
	for _, user := range users {
		out = append(out, userView(user))
	}
	return out
}

func userView(user account.User) userViewData {
	out := userViewData{
		ID:          user.ID,
		Username:    user.Username,
		DisplayName: user.DisplayName,
		Disabled:    user.Disabled,
		SuperAdmin:  user.SuperAdmin,
		CreatedAt:   user.CreatedAt.Format("2006-01-02 15:04 MST"),
	}
	if user.LastLoginAt != nil {
		out.LastLoginAt = user.LastLoginAt.Format("2006-01-02 15:04 MST")
	}
	if user.Subject != "" {
		out.SSOLinked = user.ProviderID != ""
		out.SSOOrphan = user.ProviderID == "" && user.Issuer != ""
		out.Issuer = user.Issuer
	}
	return out
}

func statusForAccountError(err error) int {
	switch {
	case errors.Is(err, account.ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, account.ErrAlreadyExists):
		return http.StatusConflict
	case errors.Is(err, account.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, account.ErrNotInitialized):
		return http.StatusServiceUnavailable
	default:
		return http.StatusBadRequest
	}
}
