package tunnel

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/debkosh/memd/server/internal/pairing"
)

// post sends a POST to the rig's main host, optionally from a given client IP
// (as the fronting proxy would report it).
func (r *rig) post(path, bodyJSON, clientIP string) *http.Response {
	r.t.Helper()
	req, err := http.NewRequest(http.MethodPost, r.server.URL+path, strings.NewReader(bodyJSON))
	if err != nil {
		r.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if clientIP != "" {
		req.Header.Set("X-Forwarded-For", clientIP)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatalf("POST %s: %v", path, err)
	}
	return resp
}

func decodeJSON(t *testing.T, resp *http.Response, v any) {
	t.Helper()
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatalf("decode: %v", err)
	}
}

func (r *rig) mintCode(bodyJSON string) (code string, expiresAt time.Time) {
	r.t.Helper()
	resp := r.post("/rc/api/codes", bodyJSON, "")
	if resp.StatusCode != http.StatusOK {
		r.t.Fatalf("mint code status = %d", resp.StatusCode)
	}
	var minted struct {
		Code      string `json:"code"`
		ExpiresAt string `json:"expires_at"`
	}
	decodeJSON(r.t, resp, &minted)
	exp, err := time.Parse(time.RFC3339, minted.ExpiresAt)
	if err != nil {
		r.t.Fatalf("code expires_at %q: %v", minted.ExpiresAt, err)
	}
	return minted.Code, exp
}

// expectInvalidCode asserts the one indistinct miss: 401 with the fixed body.
func expectInvalidCode(t *testing.T, resp *http.Response, what string) {
	t.Helper()
	var body struct {
		Error string `json:"error"`
	}
	status := resp.StatusCode
	decodeJSON(t, resp, &body)
	if status != http.StatusUnauthorized || body.Error != "invalid or expired code" {
		t.Errorf("%s: status %d error %q, want 401 %q", what, status, body.Error, "invalid or expired code")
	}
}

func TestPairingCodeMintAndRedeem(t *testing.T) {
	r := newRig(t, "")

	code, codeExp := r.mintCode(`{"ttl":45}`)
	if len(code) != 11 || code[3] != '-' || code[7] != '-' {
		t.Fatalf("code %q is not XXX-XXX-XXX", code)
	}
	for _, c := range strings.ReplaceAll(code, "-", "") {
		if !strings.ContainsRune(pairing.Alphabet, c) {
			t.Fatalf("code %q holds %q, outside the pairing alphabet", code, c)
		}
	}
	if until := time.Until(codeExp); until < 23*time.Hour || until > 25*time.Hour {
		t.Errorf("code expires %v away, want about a day", until.Round(time.Second))
	}

	// Redeem with no session at all, in the loose form a person types:
	// lower case, spaces instead of dashes, and an over-long padded label.
	r.authed.Store(false)
	typed := strings.ToLower(strings.ReplaceAll(code, "-", " "))
	longLabel := "  " + strings.Repeat("b", 80) + "  "
	resp := r.post("/rc/api/redeem", `{"code":"`+typed+`","label":"`+longLabel+`"}`, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("redeem status = %d", resp.StatusCode)
	}
	var redeemed struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
		OpenURL   string `json:"open_url"`
	}
	decodeJSON(t, resp, &redeemed)
	claims, err := ParseToken(r.key, redeemed.Token)
	if err != nil {
		t.Fatalf("redeemed token does not verify: %v", err)
	}
	if claims.UserID != testUserID {
		t.Errorf("token user = %q, want %q", claims.UserID, testUserID)
	}
	if want := strings.Repeat("b", 64); claims.Label != want {
		t.Errorf("token label = %q, want trimmed and cut to 64", claims.Label)
	}
	expires, err := time.Parse(time.RFC3339, redeemed.ExpiresAt)
	if err != nil {
		t.Fatalf("expires_at %q: %v", redeemed.ExpiresAt, err)
	}
	if got := time.Until(expires); got < 44*24*time.Hour || got > 46*24*time.Hour {
		t.Errorf("ttl 45 days: token expiry %v away", got.Round(time.Hour))
	}
	if want := viewerPathPrefix + string(TokenAgentID(redeemed.Token)) + "/"; redeemed.OpenURL != want {
		t.Errorf("open_url = %q, want %q", redeemed.OpenURL, want)
	}

	// Single use.
	expectInvalidCode(t, r.post("/rc/api/redeem", `{"code":"`+code+`","label":"x"}`, ""), "second redeem")
}

func TestPairingCodeDefaultsAndBounds(t *testing.T) {
	r := newRig(t, testViewHost)

	redeemTTL := func(mintBody string) time.Duration {
		t.Helper()
		code, _ := r.mintCode(mintBody)
		resp := r.post("/rc/api/redeem", `{"code":"`+code+`","label":"m"}`, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("redeem after mint %s: status %d", mintBody, resp.StatusCode)
		}
		var redeemed struct {
			ExpiresAt string `json:"expires_at"`
			OpenURL   string `json:"open_url"`
		}
		decodeJSON(t, resp, &redeemed)
		if redeemed.OpenURL != "" {
			t.Errorf("host mode redeem carries open_url %q", redeemed.OpenURL)
		}
		exp, _ := time.Parse(time.RFC3339, redeemed.ExpiresAt)
		return time.Until(exp)
	}

	// No body, empty body and ttl 0 all mean a year.
	for _, body := range []string{"", `{}`, `{"ttl":0}`} {
		if got := redeemTTL(body); got < 364*24*time.Hour || got > 366*24*time.Hour {
			t.Errorf("mint %q: token expiry %v away, want a year", body, got.Round(time.Hour))
		}
	}
	// Beyond the cap it is clamped.
	if got := redeemTTL(`{"ttl":99999}`); got > MaxTokenTTL+24*time.Hour {
		t.Errorf("ttl 99999 days not clamped: expiry %v away", got.Round(time.Hour))
	}
	// Negative is refused, for the token and for the code.
	for _, body := range []string{`{"ttl":-1}`, `{"code_ttl":-1}`} {
		resp := r.post("/rc/api/codes", body, "")
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("mint %s status = %d, want 400", body, resp.StatusCode)
		}
	}

	// The code's own life is the user's pick, clamped to the cap.
	codeLife := func(mintBody string) time.Duration {
		t.Helper()
		_, exp := r.mintCode(mintBody)
		return time.Until(exp)
	}
	if got := codeLife(`{"code_ttl":3}`); got < 2*time.Hour || got > 3*time.Hour+time.Minute {
		t.Errorf("code_ttl 3: code expires %v away, want 3 hours", got.Round(time.Minute))
	}
	if got := codeLife(`{"code_ttl":99999}`); got > MaxCodeLife+time.Minute {
		t.Errorf("code_ttl 99999 not clamped: code expires %v away", got.Round(time.Hour))
	}
}

func TestPairingCodeMisses(t *testing.T) {
	r := newRig(t, "")

	// A garbage code, and an empty one.
	expectInvalidCode(t, r.post("/rc/api/redeem", `{"code":"AAA-AAA-AAA","label":"x"}`, ""), "unknown code")
	expectInvalidCode(t, r.post("/rc/api/redeem", `{"code":"","label":"x"}`, ""), "empty code")

	// Minting again leaves the earlier code live.
	earlier, _ := r.mintCode(`{"code_ttl":1}`)
	later, _ := r.mintCode(`{"code_ttl":1}`)
	resp := r.post("/rc/api/redeem", `{"code":"`+earlier+`","label":"x"}`, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("earlier code redeem status = %d, want 200", resp.StatusCode)
	}

	// A code past its life is refused even though it is still stored.
	r.handler.codes.Now = func() time.Time { return time.Now().Add(time.Hour + time.Second) }
	expectInvalidCode(t, r.post("/rc/api/redeem", `{"code":"`+later+`","label":"x"}`, ""), "expired code")
}

func TestPairingCodeAuthMethodsAndThrottle(t *testing.T) {
	r := newRig(t, "")
	mainHost := r.server.Listener.Addr().String()

	// Wrong method on both routes.
	for _, path := range []string{"/rc/api/codes", "/rc/api/redeem"} {
		resp := r.request(mainHost, path, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("GET %s = %d, want 405", path, resp.StatusCode)
		}
	}

	// Minting needs a signed-in user.
	r.authed.Store(false)
	resp := r.post("/rc/api/codes", `{}`, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated mint code = %d, want 401", resp.StatusCode)
	}

	// Redeem is throttled per client IP; another IP is unaffected.
	for i := 0; i < redeemAttemptsPerWindow; i++ {
		expectInvalidCode(t, r.post("/rc/api/redeem", `{"code":"WRONGCODE"}`, "10.0.0.9"), "attempt within budget")
	}
	resp = r.post("/rc/api/redeem", `{"code":"WRONGCODE"}`, "10.0.0.9")
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("over-limit redeem = %d, want 429", resp.StatusCode)
	}
	expectInvalidCode(t, r.post("/rc/api/redeem", `{"code":"WRONGCODE"}`, "10.0.0.10"), "other IP")
}

func TestPairingCodeRoutesDisabled(t *testing.T) {
	r := newRig(t, "")
	code, _ := r.mintCode(`{}`)
	r.handler.SetEnabled(false)
	for _, path := range []string{"/rc/api/codes", "/rc/api/redeem"} {
		resp := r.post(path, `{"code":"`+code+`"}`, "")
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("disabled POST %s = %d, want 404", path, resp.StatusCode)
		}
	}
}
