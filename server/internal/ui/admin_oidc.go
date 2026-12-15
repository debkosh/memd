package ui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/debkosh/memd/server/internal/account"
	"github.com/debkosh/memd/server/internal/logs"
	"github.com/debkosh/signin"
)

// oidcConfigView is the admin-facing representation of the OIDC settings. The
// client secret is never sent back to the browser; only its presence is.
type oidcConfigView struct {
	Enabled               bool   `json:"enabled"`
	IssuerURL             string `json:"issuer_url"`
	ClientID              string `json:"client_id"`
	HasClientSecret       bool   `json:"has_client_secret"`
	RedirectURI           string `json:"redirect_uri"`
	Scopes                string `json:"scopes"`
	PostLogoutRedirectURI string `json:"post_logout_redirect_uri"`
	Active                bool   `json:"active"` // provider currently loaded
}

// adminOIDCAPI lets a super admin read and update the IdP configuration, which
// is persisted in the database and applied to the running provider live.
func (h *Handler) adminOIDCAPI(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		settings, _, err := h.accounts.GetOIDCSettings(r.Context())
		if err != nil {
			httpErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"oidc": viewFromSettings(settings, h.auth.Provider() != nil)})
	case http.MethodPut:
		h.updateOIDC(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (h *Handler) updateOIDC(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled               bool    `json:"enabled"`
		IssuerURL             string  `json:"issuer_url"`
		ClientID              string  `json:"client_id"`
		ClientSecret          *string `json:"client_secret"` // pointer: nil/absent keeps the stored secret
		RedirectURI           string  `json:"redirect_uri"`
		Scopes                string  `json:"scopes"`
		PostLogoutRedirectURI string  `json:"post_logout_redirect_uri"`
		// ReplaceProvider mints a new provider id: existing SSO users stop
		// matching and sign-ins provision fresh accounts. Leave false when the
		// same IdP merely moves to a new issuer URL — users then stay linked.
		ReplaceProvider bool `json:"replace_provider"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpErr(w, http.StatusBadRequest, err)
		return
	}

	// Start from the stored settings so an omitted client secret — and the
	// provider id that keys user identities — are preserved.
	current, _, err := h.accounts.GetOIDCSettings(r.Context())
	if err != nil {
		httpErr(w, http.StatusInternalServerError, err)
		return
	}
	settings := account.OIDCSettings{
		Enabled:               body.Enabled,
		ProviderID:            current.ProviderID,
		IssuerURL:             strings.TrimSpace(body.IssuerURL),
		ClientID:              strings.TrimSpace(body.ClientID),
		ClientSecret:          current.ClientSecret,
		RedirectURI:           strings.TrimSpace(body.RedirectURI),
		Scopes:                strings.TrimSpace(body.Scopes),
		PostLogoutRedirectURI: strings.TrimSpace(body.PostLogoutRedirectURI),
	}
	if body.ClientSecret != nil {
		settings.ClientSecret = *body.ClientSecret
	}
	if body.ReplaceProvider {
		settings.ProviderID = "" // SaveOIDCSettings mints a fresh one
	}

	if !settings.Enabled {
		if err := h.accounts.SaveOIDCSettings(r.Context(), settings); err != nil {
			httpErr(w, http.StatusInternalServerError, err)
			return
		}
		h.auth.SetProvider(nil, "")
		logs.Info("oidc disabled by super admin")
		writeJSON(w, http.StatusOK, map[string]any{"oidc": viewFromSettings(settings, false)})
		return
	}

	if settings.IssuerURL == "" || settings.ClientID == "" || settings.RedirectURI == "" || settings.ClientSecret == "" {
		httpErr(w, http.StatusBadRequest, errors.New("issuer URL, client ID, client secret, and redirect URI are required"))
		return
	}

	// Validate by performing discovery before persisting, and swap the live
	// provider only once it is saved.
	provider, err := signin.NewProvider(r.Context(), configFromSettings(settings))
	if err != nil {
		httpErr(w, http.StatusBadGateway, err)
		return
	}
	if err := h.accounts.SaveOIDCSettings(r.Context(), settings); err != nil {
		httpErr(w, http.StatusInternalServerError, err)
		return
	}
	if body.ReplaceProvider {
		logs.Info("oidc provider replaced by super admin (issuer=%s): existing SSO users are unlinked", settings.IssuerURL)
	} else {
		logs.Info("oidc configured by super admin (issuer=%s)", settings.IssuerURL)
	}
	saved, _, err := h.accounts.GetOIDCSettings(r.Context())
	if err != nil {
		httpErr(w, http.StatusInternalServerError, err)
		return
	}
	h.auth.SetProvider(provider, saved.ProviderID)
	writeJSON(w, http.StatusOK, map[string]any{"oidc": viewFromSettings(saved, true)})
}

// adminOIDCRelinkAPI adopts orphaned SSO users — accounts whose recorded issuer
// no longer matches any provider — into the currently configured provider.
// This repairs accounts stranded by an issuer-URL change that predates
// provider-slot keying. Subjects already taken under the current provider are
// skipped and reported so the admin can unlink or disable the duplicate first.
func (h *Handler) adminOIDCRelinkAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		FromIssuer string `json:"from_issuer"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpErr(w, http.StatusBadRequest, err)
		return
	}
	settings, ok, err := h.accounts.GetOIDCSettings(r.Context())
	if err != nil {
		httpErr(w, http.StatusInternalServerError, err)
		return
	}
	if !ok || settings.ProviderID == "" {
		httpErr(w, http.StatusBadRequest, errors.New("no OIDC provider is configured"))
		return
	}
	adopted, skipped, err := h.accounts.AdoptOIDCUsersIntoProvider(r.Context(), settings.ProviderID, body.FromIssuer)
	if err != nil {
		httpErr(w, http.StatusBadRequest, err)
		return
	}
	logs.Info("oidc relink from issuer %s: %d adopted, %d skipped", body.FromIssuer, adopted, len(skipped))
	writeJSON(w, http.StatusOK, map[string]any{"adopted": adopted, "skipped": skipped})
}

// configFromSettings maps the persisted settings to a normalized signin.OIDC.
func configFromSettings(s account.OIDCSettings) signin.OIDC {
	return signin.OIDC{
		IssuerURL:             strings.TrimRight(strings.TrimSpace(s.IssuerURL), "/"),
		ClientID:              strings.TrimSpace(s.ClientID),
		ClientSecret:          s.ClientSecret,
		RedirectURI:           strings.TrimSpace(s.RedirectURI),
		Scopes:                signin.ParseScopes(s.Scopes),
		PostLogoutRedirectURI: strings.TrimSpace(s.PostLogoutRedirectURI),
	}
}

func viewFromSettings(s account.OIDCSettings, active bool) oidcConfigView {
	return oidcConfigView{
		Enabled:               s.Enabled,
		IssuerURL:             s.IssuerURL,
		ClientID:              s.ClientID,
		HasClientSecret:       s.ClientSecret != "",
		RedirectURI:           s.RedirectURI,
		Scopes:                s.Scopes,
		PostLogoutRedirectURI: s.PostLogoutRedirectURI,
		Active:                active,
	}
}

// LoadOIDC sets auth's provider from the stored settings at startup. When the
// provider can't be reached it logs that and leaves local login only.
func LoadOIDC(ctx context.Context, store *account.Store, auth *signin.Handler) {
	settings, ok, err := store.GetOIDCSettings(ctx)
	if err != nil {
		logs.Warn("read oidc settings: %v", err)
		return
	}
	if !ok {
		// First boot: seed from environment if provided.
		if seeded, seededOK := seedOIDCFromEnv(); seededOK {
			if err := store.SaveOIDCSettings(ctx, seeded); err != nil {
				logs.Warn("seed oidc settings from env: %v", err)
				return
			}
			if settings, _, err = store.GetOIDCSettings(ctx); err != nil {
				logs.Warn("read oidc settings: %v", err)
				return
			}
		}
	}
	if !settings.Enabled {
		return
	}
	provider, err := signin.NewProvider(ctx, configFromSettings(settings))
	if err != nil {
		logs.Warn("oidc discovery failed; SSO disabled until reconfigured: %v", err)
		return
	}
	auth.SetProvider(provider, settings.ProviderID)
	logs.Info("OIDC SSO enabled")
}

// seedOIDCFromEnv converts environment configuration into persisted settings.
func seedOIDCFromEnv() (account.OIDCSettings, bool) {
	redirect := strings.TrimSpace(os.Getenv("OIDC_REDIRECT_URI"))
	cfg, configured, err := signin.OIDCFromEnv(strings.TrimSuffix(redirect, "/auth/callback"))
	if err == nil && configured && redirect == "" {
		err = errors.New("OIDC_REDIRECT_URI is not set")
	}
	if err != nil {
		logs.Warn("oidc env config: %v", err)
		return account.OIDCSettings{}, false
	}
	if !configured {
		return account.OIDCSettings{}, false
	}
	return account.OIDCSettings{
		Enabled:               true,
		IssuerURL:             cfg.IssuerURL,
		ClientID:              cfg.ClientID,
		ClientSecret:          cfg.ClientSecret,
		RedirectURI:           redirect,
		Scopes:                strings.Join(cfg.Scopes, " "),
		PostLogoutRedirectURI: strings.TrimSpace(os.Getenv("OIDC_POST_LOGOUT_REDIRECT_URI")),
	}, true
}
