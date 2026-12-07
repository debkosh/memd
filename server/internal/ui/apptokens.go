package ui

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/debkosh/memd/server/internal/account"
	"github.com/debkosh/memd/server/internal/logs"
	"github.com/debkosh/memd/server/internal/pairing"
)

// Phone-app pairing. OIDC accounts cannot use POST /api/auth/login and get
// nothing to re-login with, so the phone is paired from the already-signed-in
// dashboard instead: /api/app/pair mints a short-lived code, the app redeems
// it (no auth) for a long-lived revocable app token, and /api/app/session
// trades that token for a normal session cookie whenever the cookie dies.

const (
	pairingCodeTTL = 5 * time.Minute

	// Belt and braces on top of single-use + TTL: a small per-IP budget of
	// redeem attempts.
	redeemAttemptsPerWindow = 10
	redeemWindow            = time.Minute
)

var errInvalidPairingCode = errors.New("invalid or expired code")

// --- Handlers ---------------------------------------------------------------

// POST /api/app/pair (session-authenticated). Mints the user's pairing code.
func (h *Handler) appPairAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	user := userFromContext(r.Context())
	if user == nil {
		httpErr(w, http.StatusUnauthorized, errors.New("not authenticated"))
		return
	}
	code, expiresAt, err := h.appPairing.Mint(user.ID, struct{}{}, pairingCodeTTL)
	if err != nil {
		httpErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"code":       code,
		"expires_at": expiresAt.UTC().Format(time.RFC3339),
	})
}

// POST /api/app/redeem (no auth). Trades a pairing code for an app token plus
// a session cookie. Every miss is the same 401 — a caller learns nothing about
// which part failed.
func (h *Handler) appRedeemAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !h.redeemLimiter.Allow(pairing.ClientIP(r)) {
		httpErr(w, http.StatusTooManyRequests, errors.New("too many attempts; try again in a minute"))
		return
	}
	var body struct {
		Code  string `json:"code"`
		Label string `json:"label"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpErr(w, http.StatusBadRequest, err)
		return
	}
	userID, _, ok := h.appPairing.Redeem(body.Code)
	if !ok {
		httpErr(w, http.StatusUnauthorized, errInvalidPairingCode)
		return
	}
	user, err := h.accounts.UserByID(r.Context(), userID)
	if err != nil || user.Disabled {
		httpErr(w, http.StatusUnauthorized, errInvalidPairingCode)
		return
	}
	tok, secret, err := h.accounts.CreateAppToken(r.Context(), user.ID, body.Label)
	if err != nil {
		httpErr(w, http.StatusInternalServerError, err)
		return
	}
	if err := h.sessions.Issue(w, r, sessionData{
		UserID:     user.ID,
		Username:   user.Username,
		SuperAdmin: user.SuperAdmin,
	}); err != nil {
		httpErr(w, http.StatusInternalServerError, err)
		return
	}
	logs.InfoUser(user.ID, "paired a device (token id=%s, label=%q)", tok.ID, tok.Label)
	writeJSON(w, http.StatusOK, map[string]any{
		"token": secret,
		"user":  sessionUserFromAccount(user),
	})
}

// POST /api/app/session (bearer app token). Issues a fresh session cookie —
// the app's re-login path once the previous cookie has expired.
func (h *Handler) appSessionAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	tok, user, ok := h.appTokenUser(w, r)
	if !ok {
		return
	}
	// Best effort: a failed timestamp write must not fail the re-login.
	if err := h.accounts.TouchAppToken(r.Context(), tok.ID); err != nil {
		logs.Warn("app token touch failed (id=%s): %v", tok.ID, err)
	}
	if err := h.sessions.Issue(w, r, sessionData{
		UserID:     user.ID,
		Username:   user.Username,
		SuperAdmin: user.SuperAdmin,
	}); err != nil {
		httpErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": sessionUserFromAccount(user)})
}

// GET /api/app/tokens (session-authenticated). The user's paired phones.
func (h *Handler) appTokensAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	user := userFromContext(r.Context())
	if user == nil {
		httpErr(w, http.StatusUnauthorized, errors.New("not authenticated"))
		return
	}
	toks, err := h.accounts.ListAppTokens(r.Context(), user.ID)
	if err != nil {
		httpErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": appTokenViews(toks)})
}

// DELETE /api/app/tokens/{id} (session) and DELETE /api/app/tokens/self
// (bearer app token — the app's sign-out). Auth is resolved here rather than
// via requireUser because the /self variant carries no cookie.
func (h *Handler) appTokenAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/app/tokens/"), "/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	if id == "self" {
		raw, ok := bearerToken(r)
		if !ok {
			httpErr(w, http.StatusUnauthorized, errInvalidAppToken)
			return
		}
		if err := h.accounts.RevokeAppTokenByToken(r.Context(), raw); err != nil {
			httpErr(w, http.StatusUnauthorized, errInvalidAppToken)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	user, ok := h.currentUser(w, r)
	if !ok {
		httpErr(w, http.StatusUnauthorized, errors.New("not authenticated"))
		return
	}
	if err := h.accounts.RevokeAppToken(r.Context(), user.ID, id); err != nil {
		httpErr(w, statusForAccountError(err), err)
		return
	}
	logs.InfoUser(user.ID, "un-paired device token id=%s", id)
	w.WriteHeader(http.StatusNoContent)
}

var errInvalidAppToken = errors.New("invalid or revoked token")

// appTokenUser authenticates a bearer app token and loads its (active) user.
// On failure it writes the 401 itself and returns ok=false.
func (h *Handler) appTokenUser(w http.ResponseWriter, r *http.Request) (account.AppToken, account.User, bool) {
	raw, ok := bearerToken(r)
	if !ok {
		httpErr(w, http.StatusUnauthorized, errInvalidAppToken)
		return account.AppToken{}, account.User{}, false
	}
	tok, err := h.accounts.AppTokenByToken(r.Context(), raw)
	if err != nil {
		httpErr(w, http.StatusUnauthorized, errInvalidAppToken)
		return account.AppToken{}, account.User{}, false
	}
	user, err := h.accounts.UserByID(r.Context(), tok.UserID)
	if err != nil || user.Disabled {
		httpErr(w, http.StatusUnauthorized, errInvalidAppToken)
		return account.AppToken{}, account.User{}, false
	}
	return tok, user, true
}

func bearerToken(r *http.Request) (string, bool) {
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(auth) <= len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return "", false
	}
	raw := strings.TrimSpace(auth[len(prefix):])
	return raw, raw != ""
}

type appTokenView struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	CreatedAt  string `json:"created_at"`
	LastUsedAt string `json:"last_used_at,omitempty"`
}

func appTokenViews(toks []account.AppToken) []appTokenView {
	out := make([]appTokenView, 0, len(toks))
	for _, tok := range toks {
		v := appTokenView{
			ID:        tok.ID,
			Label:     tok.Label,
			CreatedAt: tok.CreatedAt.UTC().Format(time.RFC3339),
		}
		if tok.LastUsedAt != nil {
			v.LastUsedAt = tok.LastUsedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, v)
	}
	return out
}
