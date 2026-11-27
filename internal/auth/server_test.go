package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
)

type fakeConnector struct {
	mu        sync.Mutex
	connected map[string]bool
	accounts  map[string][]AccountStatus
	began     []string
	finished  []string
	removed   []string
	failBegin error
}

func (f *fakeConnector) Connected(tenantID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected[tenantID] || len(f.accounts[tenantID]) > 0
}

func (f *fakeConnector) Accounts(tenantID string) ([]AccountStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]AccountStatus(nil), f.accounts[tenantID]...), nil
}

func (f *fakeConnector) Providers() []ProviderOption {
	return []ProviderOption{{ID: "google", Name: "Gmail"}, {ID: "microsoft", Name: "Outlook"}}
}

func (f *fakeConnector) Begin(tenantID, provider, label, reconnectAccountID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failBegin != nil {
		return "", f.failBegin
	}
	f.began = append(f.began, tenantID+":"+provider+":"+label+":"+reconnectAccountID)
	return "https://provider.example/authorize?state=state-" + tenantID + "-" + label, nil
}

func (f *fakeConnector) Finish(_ context.Context, tenantID, provider, state, code string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.HasPrefix(state, "state-"+tenantID+"-") || code == "" {
		return UserError("this connection attempt has expired")
	}
	label := strings.TrimPrefix(state, "state-"+tenantID+"-")
	if f.accounts == nil {
		f.accounts = map[string][]AccountStatus{}
	}
	f.accounts[tenantID] = append(f.accounts[tenantID], AccountStatus{ID: "acct-" + label, Provider: provider, ProviderName: provider, Label: label, Email: label + "@example.com"})
	f.finished = append(f.finished, state)
	return nil
}

func (f *fakeConnector) Remove(tenantID, accountID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	kept := f.accounts[tenantID][:0]
	found := false
	for _, a := range f.accounts[tenantID] {
		if a.ID == accountID {
			found = true
			continue
		}
		kept = append(kept, a)
	}
	if !found {
		return ErrNotFound
	}
	f.accounts[tenantID] = kept
	f.removed = append(f.removed, accountID)
	return nil
}

type harness struct {
	t         *testing.T
	srv       *httptest.Server
	store     *Store
	connector *fakeConnector
	client    *http.Client
	base      string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	h := &harness{t: t, store: store, connector: &fakeConnector{connected: map[string]bool{}}}
	mux := http.NewServeMux()
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	h.base = h.srv.URL + "/mail"

	as, err := NewServer(Config{PublicURL: h.base, Store: store, Connector: h.connector})
	if err != nil {
		t.Fatal(err)
	}
	as.Register(mux)
	mux.Handle("/mail", as.RequireToken(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "tenant="+TenantFromContext(r.Context()))
	})))

	jar, _ := cookiejar.New(nil)
	h.client = &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return h
}

func (h *harness) registerClient(redirect string) string {
	h.t.Helper()
	body := `{"redirect_uris":["` + redirect + `"],"token_endpoint_auth_method":"none","client_name":"Test client"}`
	resp, err := h.client.Post(h.base+"/oauth/register", "application/json", strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		h.t.Fatalf("register: %d %s", resp.StatusCode, b)
	}
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return out["client_id"].(string)
}

const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXkdBjftJeZ4CVP"

func challenge() string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

var requestField = regexp.MustCompile(`name="request" value="([^"]+)"`)

func (h *harness) beginAuthorize(clientID, redirect string) string {
	h.t.Helper()
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirect},
		"code_challenge":        {challenge()},
		"code_challenge_method": {"S256"},
		"state":                 {"xyz"},
		"resource":              {h.base},
	}
	resp, err := h.client.Get(h.base + "/oauth/authorize?" + q.Encode())
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("authorize: %d %s", resp.StatusCode, b)
	}
	m := requestField.FindSubmatch(b)
	if m == nil {
		h.t.Fatalf("no request id in login page: %s", b)
	}
	return string(m[1])
}

func (h *harness) submitKey(reqID, key string) *http.Response {
	h.t.Helper()
	resp, err := h.client.PostForm(h.base+"/oauth/authorize", url.Values{"request": {reqID}, "key": {key}})
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func (h *harness) tokenRequest(form url.Values) (int, map[string]any) {
	h.t.Helper()
	resp, err := h.client.PostForm(h.base+"/oauth/token", form)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (h *harness) callMCP(token string) (int, string) {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.base, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func codeFrom(t *testing.T, resp *http.Response, redirect string) string {
	t.Helper()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expected redirect, got %d", resp.StatusCode)
	}
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if !strings.HasPrefix(loc.String(), redirect) {
		t.Fatalf("redirected to %s, want %s", loc, redirect)
	}
	if loc.Query().Get("state") != "xyz" {
		t.Fatalf("state not echoed: %s", loc)
	}
	return loc.Query().Get("code")
}

func TestFullFlowForConnectedTenant(t *testing.T) {
	h := newHarness(t)
	tenant, key, err := h.store.AddTenant("alice")
	if err != nil {
		t.Fatal(err)
	}
	h.connector.connected[tenant.ID] = true

	redirect := "http://localhost:33418/callback"
	clientID := h.registerClient(redirect)
	code := codeFrom(t, h.submitKey(h.beginAuthorize(clientID, redirect), key), redirect)

	status, tok := h.tokenRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {clientID},
		"redirect_uri":  {redirect},
		"code_verifier": {verifier},
	})
	if status != http.StatusOK {
		t.Fatalf("token: %d %v", status, tok)
	}
	access := tok["access_token"].(string)

	if status, body := h.callMCP(access); status != http.StatusOK || body != "tenant="+tenant.ID {
		t.Fatalf("mcp call: %d %q", status, body)
	}

	if status, _ := h.tokenRequest(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID}, "code_verifier": {verifier}}); status != http.StatusBadRequest {
		t.Fatalf("code reuse allowed: %d", status)
	}

	refresh := tok["refresh_token"].(string)
	status, tok2 := h.tokenRequest(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}})
	if status != http.StatusOK {
		t.Fatalf("refresh: %d %v", status, tok2)
	}
	if status, _ := h.tokenRequest(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}}); status != http.StatusBadRequest {
		t.Fatalf("refresh token reuse allowed: %d", status)
	}

	if err := h.store.SetStatus("alice", StatusDisabled); err != nil {
		t.Fatal(err)
	}
	if status, _ := h.callMCP(tok2["access_token"].(string)); status != http.StatusUnauthorized {
		t.Fatalf("disabled tenant still authorised: %d", status)
	}
}

func TestMCPRequiresToken(t *testing.T) {
	h := newHarness(t)
	req, _ := http.NewRequest(http.MethodPost, h.base, nil)
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("WWW-Authenticate"), "/.well-known/oauth-protected-resource/mail") {
		t.Fatalf("WWW-Authenticate: %q", resp.Header.Get("WWW-Authenticate"))
	}
	if status, _ := h.callMCP("wat_forged"); status != http.StatusUnauthorized {
		t.Fatalf("forged token accepted: %d", status)
	}
}

func TestWrongKeyAndBadVerifier(t *testing.T) {
	h := newHarness(t)
	tenant, key, _ := h.store.AddTenant("bob")
	h.connector.connected[tenant.ID] = true
	redirect := "https://claude.ai/api/mcp/auth_callback"
	clientID := h.registerClient(redirect)

	reqID := h.beginAuthorize(clientID, redirect)
	if resp := h.submitKey(reqID, "mak_wrong"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong key: %d", resp.StatusCode)
	}
	code := codeFrom(t, h.submitKey(reqID, key), redirect)
	status, _ := h.tokenRequest(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {clientID},
		"code_verifier": {strings.Repeat("x", 50)},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("bad verifier accepted: %d", status)
	}
}

func TestAuthorizeRejectsUnregisteredRedirect(t *testing.T) {
	h := newHarness(t)
	clientID := h.registerClient("https://claude.ai/api/mcp/auth_callback")
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {"https://evil.example/cb"},
		"code_challenge":        {challenge()},
		"code_challenge_method": {"S256"},
	}
	resp, err := h.client.Get(h.base + "/oauth/authorize?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestRegisterRejectsRemoteHTTPRedirect(t *testing.T) {
	h := newHarness(t)
	resp, err := h.client.Post(h.base+"/oauth/register", "application/json",
		strings.NewReader(`{"redirect_uris":["http://evil.example/cb"]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func (h *harness) postForm(path string, form url.Values) *http.Response {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.base+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func (h *harness) page(path string) (*http.Response, string) {
	h.t.Helper()
	resp, err := h.client.Get(h.base + path)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func TestTenantWithoutAccountsConnectsOneThenContinues(t *testing.T) {
	h := newHarness(t)
	tenant, key, _ := h.store.AddTenant("carol")
	redirect := "http://127.0.0.1:9999/cb"
	clientID := h.registerClient(redirect)

	resp := h.submitKey(h.beginAuthorize(clientID, redirect), key)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/mail/accounts" {
		t.Fatalf("expected redirect to the accounts page, got %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if _, body := h.page("/accounts"); strings.Contains(body, "Continue to your app") || !strings.Contains(body, "Connect Gmail") || !strings.Contains(body, "Connect Outlook") {
		t.Fatalf("accounts page before connecting: %s", body)
	}
	if early, _ := h.page("/accounts/continue"); early.StatusCode != http.StatusSeeOther || early.Header.Get("Location") != "/mail/accounts" {
		t.Fatalf("continue before connecting: %d %s", early.StatusCode, early.Header.Get("Location"))
	}

	begun := h.postForm("/accounts/connect", url.Values{"provider": {"google"}, "label": {"personal"}})
	if begun.StatusCode != http.StatusSeeOther || !strings.HasPrefix(begun.Header.Get("Location"), "https://provider.example/authorize") {
		t.Fatalf("connect: %d %s", begun.StatusCode, begun.Header.Get("Location"))
	}
	state := "state-" + tenant.ID + "-personal"
	callback, _ := h.page("/connect/google/callback?state=" + state + "&code=abc")
	if callback.StatusCode != http.StatusSeeOther || callback.Header.Get("Location") != "/mail/accounts?notice=connected" {
		t.Fatalf("callback: %d %s", callback.StatusCode, callback.Header.Get("Location"))
	}
	if _, body := h.page("/accounts?notice=connected"); !strings.Contains(body, "personal@example.com") || !strings.Contains(body, "Continue to your app") {
		t.Fatalf("accounts page after connecting: %s", body)
	}

	cont, err := h.client.Get(h.base + "/accounts/continue")
	if err != nil {
		t.Fatal(err)
	}
	cont.Body.Close()
	if code := codeFrom(t, cont, redirect); code == "" {
		t.Fatal("no code after connecting")
	}
	if again, _ := h.page("/accounts/continue"); again.StatusCode != http.StatusBadRequest {
		t.Fatalf("the pending sign-in was usable twice: %d", again.StatusCode)
	}
}

func TestCallbackNeedsTheSessionOfTheTenantThatStartedIt(t *testing.T) {
	h := newHarness(t)
	starter, _, _ := h.store.AddTenant("dana")
	_, otherKey, _ := h.store.AddTenant("eve")
	callback := "/connect/microsoft/callback?state=state-" + starter.ID + "-work&code=abc"

	bare := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := bare.Get(h.base + callback)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("callback without a session: %d", resp.StatusCode)
	}

	h.postForm("/accounts", url.Values{"key": {otherKey}})
	if signedInAsOther, _ := h.page(callback); signedInAsOther.StatusCode != http.StatusBadRequest {
		t.Fatalf("callback in another tenant's browser: %d", signedInAsOther.StatusCode)
	}
	if len(h.connector.finished) != 0 {
		t.Fatalf("an account was connected: %v", h.connector.finished)
	}
}

func TestCallbackReportsProviderRefusalAndBadState(t *testing.T) {
	h := newHarness(t)
	_, key, _ := h.store.AddTenant("gina")
	h.postForm("/accounts", url.Values{"key": {key}})
	refused, body := h.page("/connect/google/callback?error=access_denied")
	if refused.StatusCode != http.StatusBadRequest || !strings.Contains(body, "access_denied") {
		t.Fatalf("refusal: %d %s", refused.StatusCode, body)
	}
	stale, body := h.page("/connect/google/callback?state=unknown&code=abc")
	if stale.StatusCode != http.StatusBadRequest || !strings.Contains(body, "expired") {
		t.Fatalf("bad state: %d %s", stale.StatusCode, body)
	}
	if len(h.connector.finished) != 0 {
		t.Fatal("an account was connected from a bad callback")
	}
}

func TestAccountChangesNeedASessionAndTheSameOrigin(t *testing.T) {
	h := newHarness(t)
	_, key, _ := h.store.AddTenant("erin")
	if resp := h.postForm("/accounts/connect", url.Values{"provider": {"google"}, "label": {"personal"}}); resp.Header.Get("Location") != "/mail/accounts" {
		t.Fatalf("connect without a session went to %q", resp.Header.Get("Location"))
	}
	if resp := h.postForm("/accounts", url.Values{"key": {key}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("sign-in: %d", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodPost, h.base+"/accounts/remove", strings.NewReader("account=acct-personal"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(h.connector.began) != 0 || len(h.connector.removed) != 0 {
		t.Fatalf("connector reached: began %v removed %v", h.connector.began, h.connector.removed)
	}
}

func TestOnlyUserErrorsAreShown(t *testing.T) {
	h := newHarness(t)
	_, key, _ := h.store.AddTenant("fred")
	h.postForm("/accounts", url.Values{"key": {key}})

	h.connector.failBegin = UserError("an account with that label already exists")
	req, _ := http.NewRequest(http.MethodPost, h.base+"/accounts/connect", strings.NewReader("provider=google&label=personal"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, _ := h.client.Do(req)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "An account with that label already exists.") {
		t.Fatalf("user error not shown: %s", body)
	}

	h.connector.failBegin = errors.New("dial tcp 10.0.0.1: secret detail")
	req, _ = http.NewRequest(http.MethodPost, h.base+"/accounts/connect", strings.NewReader("provider=google&label=personal"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, _ = h.client.Do(req)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), "secret detail") {
		t.Fatalf("internal error leaked: %s", body)
	}
}

func TestMetadataEndpoints(t *testing.T) {
	h := newHarness(t)
	for _, path := range []string{
		"/.well-known/oauth-authorization-server/mail",
		"/.well-known/oauth-protected-resource/mail",
		"/mail/.well-known/oauth-authorization-server",
	} {
		resp, err := h.client.Get(h.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
		if out["issuer"] != nil && out["issuer"] != h.base {
			t.Fatalf("%s issuer %v", path, out["issuer"])
		}
		if out["resource"] != nil && out["resource"] != h.base {
			t.Fatalf("%s resource %v", path, out["resource"])
		}
	}
}

func TestRotateKeyRevokesTokens(t *testing.T) {
	h := newHarness(t)
	tenant, oldKey, _ := h.store.AddTenant("dave")
	if err := h.store.SaveToken("wat_x", "access", tenant.ID, "c", timeNowPlusHour()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.RotateKey("dave"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.LookupToken("wat_x", "access"); err == nil {
		t.Fatal("token survived key rotation")
	}
	if _, err := h.store.TenantByKey(oldKey); err == nil {
		t.Fatal("old key still valid")
	}
}

func TestAPITokenAuthorisesAndIsRevokedByRotation(t *testing.T) {
	h := newHarness(t)
	tenant, _, _ := h.store.AddTenant("erin")
	imported := strings.Repeat("ab", 32)
	if _, err := h.store.AddAPIToken("erin", imported); err != nil {
		t.Fatal(err)
	}
	if status, body := h.callMCP(imported); status != http.StatusOK || body != "tenant="+tenant.ID {
		t.Fatalf("api token: %d %q", status, body)
	}
	if status, _ := h.tokenRequest(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {imported}, "client_id": {"x"}}); status == http.StatusOK {
		t.Fatal("api token accepted as a refresh token")
	}
	if _, err := h.store.AddAPIToken("erin", "short"); err == nil {
		t.Fatal("short token accepted")
	}
	if _, err := h.store.RotateKey("erin"); err != nil {
		t.Fatal(err)
	}
	if status, _ := h.callMCP(imported); status != http.StatusUnauthorized {
		t.Fatalf("api token survived rotation: %d", status)
	}
}

func TestAccountsLoginFromBrowserWithNullOrigin(t *testing.T) {
	h := newHarness(t)
	_, key, _ := h.store.AddTenant("fay")
	post := func(origin, site string) int {
		req, _ := http.NewRequest(http.MethodPost, h.base+"/accounts", strings.NewReader(url.Values{"key": {key}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin)
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		resp, err := h.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post("null", "same-origin"); code != http.StatusSeeOther {
		t.Fatalf("same-origin form post with null Origin: %d", code)
	}
	if code := post("https://evil.example", "cross-site"); code != http.StatusBadRequest {
		t.Fatalf("cross-site post accepted: %d", code)
	}
	if code := post("https://evil.example", ""); code != http.StatusBadRequest {
		t.Fatalf("foreign Origin accepted: %d", code)
	}
}
