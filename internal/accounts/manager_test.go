package accounts

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dovijoel/mail-mcp/internal/auth"
	"github.com/dovijoel/mail-mcp/internal/vault"
)

const apiScope = "https://api.example/mail"

type fakeIssuer struct {
	t   *testing.T
	srv *httptest.Server

	mu            sync.Mutex
	email         string
	grantedScope  string
	omitRefresh   bool
	revoked       bool
	rotateRefresh bool
	refreshCalls  int32
	lastForm      url.Values
	generation    int
}

func idToken(email string) string {
	claims, _ := json.Marshal(map[string]string{"email": email})
	return "header." + base64.RawURLEncoding.EncodeToString(claims) + ".signature"
}

func newIssuer(t *testing.T) *fakeIssuer {
	f := &fakeIssuer{t: t, email: "dovi@example.com", grantedScope: "openid email " + apiScope}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		f.lastForm = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		if r.PostForm.Get("client_secret") != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
			return
		}
		f.generation++
		out := map[string]any{"access_token": fmt.Sprintf("access-%d", f.generation), "expires_in": 3600, "scope": f.grantedScope}
		switch r.PostForm.Get("grant_type") {
		case "authorization_code":
			out["id_token"] = idToken(f.email)
			if !f.omitRefresh {
				out["refresh_token"] = "refresh-1"
			}
		case "refresh_token":
			atomic.AddInt32(&f.refreshCalls, 1)
			if f.revoked {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant", "error_description": "Token has been expired or revoked."})
				return
			}
			if f.rotateRefresh {
				out["refresh_token"] = fmt.Sprintf("refresh-rotated-%d", f.generation)
			}
		}
		json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

type fixture struct {
	manager *Manager
	store   *Store
	auth    *auth.Store
	issuer  *fakeIssuer
	tenant  auth.Tenant
	clock   *time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	authStore, err := auth.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { authStore.Close() })
	v, _ := vault.New(vault.GenerateKey())
	store, err := OpenStore(authStore.DB(), v)
	if err != nil {
		t.Fatal(err)
	}
	issuer := newIssuer(t)
	manager := NewManager(Options{
		Store:     store,
		PublicURL: "https://mcp.example.com/mail/",
		Providers: []OAuthProvider{
			{ID: "google", Name: "Gmail", ClientID: "client", ClientSecret: "secret", AuthURL: "https://provider.example/authorize", TokenURL: issuer.srv.URL, Scopes: []string{"openid", "email", apiScope}, RequiredScopes: []string{apiScope}},
			{ID: "unconfigured", Name: "Nope"},
		},
	})
	now := time.Now()
	manager.now = func() time.Time { return now }
	tenant, _, _ := authStore.AddTenant("dovi")
	return &fixture{manager: manager, store: store, auth: authStore, issuer: issuer, tenant: tenant, clock: &now}
}

func (f *fixture) connect(t *testing.T, label string) Account {
	t.Helper()
	target, err := f.manager.Begin(f.tenant.ID, "google", label, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.manager.Finish(context.Background(), f.tenant.ID, "google", stateOf(t, target), "code-1"); err != nil {
		t.Fatal(err)
	}
	accounts, _ := f.manager.List(f.tenant.ID)
	for _, a := range accounts {
		if a.Label == NormalizeLabel(label) {
			return a
		}
	}
	t.Fatalf("account %q was not stored", label)
	return Account{}
}

func stateOf(t *testing.T, target string) string {
	t.Helper()
	parsed, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Query().Get("state")
}

func userMessage(err error) string {
	var shown auth.UserError
	if errors.As(err, &shown) {
		return string(shown)
	}
	return ""
}

func TestOnlyConfiguredProvidersAreOffered(t *testing.T) {
	f := newFixture(t)
	offered := f.manager.Providers()
	if len(offered) != 1 || offered[0].ID != "google" {
		t.Fatalf("providers: %+v", offered)
	}
	if _, err := f.manager.Begin(f.tenant.ID, "unconfigured", "x", ""); userMessage(err) == "" {
		t.Fatalf("begin with an unconfigured provider: %v", err)
	}
}

func TestConnectStoresAnEncryptedTokenAndSendsPKCE(t *testing.T) {
	f := newFixture(t)
	target, err := f.manager.Begin(f.tenant.ID, "google", " Personal ", "")
	if err != nil {
		t.Fatal(err)
	}
	q, _ := url.Parse(target)
	params := q.Query()
	if params.Get("redirect_uri") != "https://mcp.example.com/mail/connect/google/callback" || params.Get("code_challenge_method") != "S256" || params.Get("code_challenge") == "" {
		t.Fatalf("authorize URL: %s", target)
	}
	if err := f.manager.Finish(context.Background(), f.tenant.ID, "google", params.Get("state"), "code-1"); err != nil {
		t.Fatal(err)
	}
	if f.issuer.lastForm.Get("code_verifier") == "" || f.issuer.lastForm.Get("code") != "code-1" {
		t.Fatalf("token request: %v", f.issuer.lastForm)
	}

	accounts, _ := f.manager.List(f.tenant.ID)
	if len(accounts) != 1 || accounts[0].Label != "personal" || accounts[0].Email != "dovi@example.com" || accounts[0].Status != StatusActive {
		t.Fatalf("accounts: %+v", accounts)
	}
	var sealed []byte
	f.auth.DB().QueryRow(`SELECT token FROM mail_accounts WHERE id = ?`, accounts[0].ID).Scan(&sealed)
	if len(sealed) == 0 || bytes.Contains(sealed, []byte("refresh-1")) || bytes.Contains(sealed, []byte("access-1")) {
		t.Fatal("the token column is empty or holds a token in the clear")
	}
	token, err := f.store.Token(accounts[0].ID)
	if err != nil || token.Refresh != "refresh-1" || token.Access != "access-1" {
		t.Fatalf("stored token %+v, %v", token, err)
	}
	if err := f.manager.Finish(context.Background(), f.tenant.ID, "google", params.Get("state"), "code-1"); userMessage(err) == "" {
		t.Fatalf("a state was accepted twice: %v", err)
	}
}

func TestConnectRefusals(t *testing.T) {
	cases := map[string]func(f *fixture){
		"permission withheld": func(f *fixture) { f.issuer.grantedScope = "openid email" },
		"no refresh token":    func(f *fixture) { f.issuer.omitRefresh = true },
		"no address":          func(f *fixture) { f.issuer.email = "" },
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			arrange(f)
			target, _ := f.manager.Begin(f.tenant.ID, "google", "personal", "")
			err := f.manager.Finish(context.Background(), f.tenant.ID, "google", stateOf(t, target), "code-1")
			if userMessage(err) == "" {
				t.Fatalf("expected a refusal the user can read, got %v", err)
			}
			if accounts, _ := f.manager.List(f.tenant.ID); len(accounts) != 0 {
				t.Fatalf("an account was stored anyway: %+v", accounts)
			}
		})
	}
}

func TestLabelsAndAddressesAreUniquePerTenant(t *testing.T) {
	f := newFixture(t)
	f.connect(t, "personal")
	if _, err := f.manager.Begin(f.tenant.ID, "google", "PERSONAL", ""); userMessage(err) == "" {
		t.Fatalf("duplicate label: %v", err)
	}
	if _, err := f.manager.Begin(f.tenant.ID, "google", "has space", ""); userMessage(err) == "" {
		t.Fatalf("bad label: %v", err)
	}
	target, _ := f.manager.Begin(f.tenant.ID, "google", "second", "")
	err := f.manager.Finish(context.Background(), f.tenant.ID, "google", stateOf(t, target), "code-2")
	if !strings.Contains(userMessage(err), "already connected under the label personal") {
		t.Fatalf("same mailbox under a second label: %v", err)
	}

	other, _, _ := f.auth.AddTenant("someone-else")
	target, err = f.manager.Begin(other.ID, "google", "personal", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.manager.Finish(context.Background(), other.ID, "google", stateOf(t, target), "code-3"); err != nil {
		t.Fatalf("another tenant connecting the same label and mailbox: %v", err)
	}
}

func TestStateFromAnotherProviderOrPastItsExpiryIsRefused(t *testing.T) {
	f := newFixture(t)
	target, _ := f.manager.Begin(f.tenant.ID, "google", "personal", "")
	if err := f.manager.Finish(context.Background(), f.tenant.ID, "microsoft", stateOf(t, target), "code"); userMessage(err) == "" {
		t.Fatalf("state used on another provider's callback: %v", err)
	}
	target, _ = f.manager.Begin(f.tenant.ID, "google", "personal", "")
	*f.clock = f.clock.Add(connectTTL + time.Minute)
	if err := f.manager.Finish(context.Background(), f.tenant.ID, "google", stateOf(t, target), "code"); userMessage(err) == "" {
		t.Fatalf("expired state accepted: %v", err)
	}
}

func TestAccessTokenIsReusedUntilNearExpiryThenRefreshed(t *testing.T) {
	f := newFixture(t)
	account := f.connect(t, "personal")
	ctx := context.Background()

	first, err := f.manager.AccessToken(ctx, account, "")
	if err != nil || first != "access-1" {
		t.Fatalf("first token %q, %v", first, err)
	}
	if atomic.LoadInt32(&f.issuer.refreshCalls) != 0 {
		t.Fatal("a fresh token was refreshed")
	}

	*f.clock = f.clock.Add(time.Hour - time.Minute)
	second, err := f.manager.AccessToken(ctx, account, "")
	if err != nil || second == first {
		t.Fatalf("token near expiry was not renewed: %q, %v", second, err)
	}
	stored, _ := f.store.Token(account.ID)
	if stored.Access != second || stored.Refresh != "refresh-1" {
		t.Fatalf("stored token after refresh: %+v", stored)
	}
}

func TestRotatedRefreshTokenIsPersisted(t *testing.T) {
	f := newFixture(t)
	account := f.connect(t, "personal")
	f.issuer.rotateRefresh = true
	*f.clock = f.clock.Add(2 * time.Hour)
	if _, err := f.manager.AccessToken(context.Background(), account, ""); err != nil {
		t.Fatal(err)
	}
	stored, _ := f.store.Token(account.ID)
	if !strings.HasPrefix(stored.Refresh, "refresh-rotated-") {
		t.Fatalf("the rotated refresh token was dropped: %+v", stored)
	}
	*f.clock = f.clock.Add(2 * time.Hour)
	if _, err := f.manager.AccessToken(context.Background(), account, ""); err != nil {
		t.Fatal(err)
	}
	if got := f.issuer.lastForm.Get("refresh_token"); got != stored.Refresh {
		t.Fatalf("the next refresh used %q, want the rotated %q", got, stored.Refresh)
	}
}

func TestConcurrentCallsRefreshOnce(t *testing.T) {
	f := newFixture(t)
	account := f.connect(t, "personal")
	*f.clock = f.clock.Add(2 * time.Hour)
	var wg sync.WaitGroup
	tokens := make([]string, 12)
	for i := range tokens {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tokens[i], _ = f.manager.AccessToken(context.Background(), account, "")
		}()
	}
	wg.Wait()
	if calls := atomic.LoadInt32(&f.issuer.refreshCalls); calls != 1 {
		t.Fatalf("%d refreshes for one expiry", calls)
	}
	for _, token := range tokens {
		if token != tokens[0] || token == "" {
			t.Fatalf("callers got different tokens: %v", tokens)
		}
	}
}

func TestRevokedGrantMarksTheAccountAndReconnectRestoresIt(t *testing.T) {
	f := newFixture(t)
	account := f.connect(t, "personal")
	f.issuer.revoked = true
	*f.clock = f.clock.Add(2 * time.Hour)

	_, err := f.manager.AccessToken(context.Background(), account, "")
	var reconnect ReconnectError
	if !errors.As(err, &reconnect) || !strings.Contains(err.Error(), "https://mcp.example.com/mail/accounts") {
		t.Fatalf("expected a reconnect error naming the accounts page, got %v", err)
	}
	statuses, _ := f.manager.Accounts(f.tenant.ID)
	if len(statuses) != 1 || !statuses[0].NeedsReconnect {
		t.Fatalf("statuses: %+v", statuses)
	}

	f.issuer.revoked = false
	f.issuer.email = "someone-else@example.com"
	target, err := f.manager.Begin(f.tenant.ID, "google", "", account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if hint, _ := url.Parse(target); hint.Query().Get("login_hint") != "dovi@example.com" {
		t.Fatalf("reconnect URL lacks the login hint: %s", target)
	}
	if err := f.manager.Finish(context.Background(), f.tenant.ID, "google", stateOf(t, target), "code"); !strings.Contains(userMessage(err), "belongs to dovi@example.com") {
		t.Fatalf("reconnecting as a different mailbox: %v", err)
	}

	f.issuer.email = "dovi@example.com"
	target, _ = f.manager.Begin(f.tenant.ID, "google", "", account.ID)
	if err := f.manager.Finish(context.Background(), f.tenant.ID, "google", stateOf(t, target), "code"); err != nil {
		t.Fatal(err)
	}
	statuses, _ = f.manager.Accounts(f.tenant.ID)
	if len(statuses) != 1 || statuses[0].NeedsReconnect {
		t.Fatalf("statuses after reconnect: %+v", statuses)
	}
	if _, err := f.manager.AccessToken(context.Background(), account, ""); err != nil {
		t.Fatalf("token after reconnect: %v", err)
	}
}

func TestReconnectAndRemoveAreScopedToTheOwningTenant(t *testing.T) {
	f := newFixture(t)
	account := f.connect(t, "personal")
	other, _, _ := f.auth.AddTenant("someone-else")
	if _, err := f.manager.Begin(other.ID, "google", "", account.ID); userMessage(err) == "" {
		t.Fatalf("another tenant began a reconnect: %v", err)
	}
	if err := f.manager.Remove(other.ID, account.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another tenant removed the account: %v", err)
	}
	if err := f.manager.Remove(f.tenant.ID, account.ID); err != nil {
		t.Fatal(err)
	}
	if f.manager.Connected(f.tenant.ID) {
		t.Fatal("tenant still reported as connected")
	}
}

func TestRemovingATenantRemovesItsAccounts(t *testing.T) {
	f := newFixture(t)
	account := f.connect(t, "personal")
	if err := f.auth.DeleteTenant(f.tenant.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Token(account.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the stored token outlived its tenant: %v", err)
	}
}

func TestHTTPClientSendsTheTokenAndRetriesOnceAfterA401(t *testing.T) {
	f := newFixture(t)
	account := f.connect(t, "personal")
	var seen []string
	var bodies []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Header.Get("Authorization"))
		bodies = append(bodies, string(body))
		if len(seen) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		io.WriteString(w, "ok")
	}))
	defer api.Close()

	resp, err := f.manager.HTTPClient(account).Post(api.URL, "application/json", strings.NewReader(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(seen) != 2 {
		t.Fatalf("status %d after %d attempts", resp.StatusCode, len(seen))
	}
	if seen[0] != "Bearer access-1" || seen[1] == seen[0] || !strings.HasPrefix(seen[1], "Bearer access-") {
		t.Fatalf("authorization headers: %v", seen)
	}
	if bodies[0] != `{"a":1}` || bodies[1] != `{"a":1}` {
		t.Fatalf("the body was not replayed: %v", bodies)
	}
}

func TestScopeComparisonIgnoresTheGraphPrefixAndCase(t *testing.T) {
	p := MicrosoftProvider("id", "secret", "")
	if missing := p.missingScopes("openid email https://graph.microsoft.com/Mail.ReadWrite https://graph.microsoft.com/mail.send Calendars.ReadWrite"); len(missing) != 0 {
		t.Fatalf("missing %v", missing)
	}
	if missing := p.missingScopes("openid Mail.ReadWrite"); len(missing) != 2 {
		t.Fatalf("missing %v", missing)
	}
	if !strings.Contains(p.AuthURL, "/consumers/") {
		t.Fatalf("default directory: %s", p.AuthURL)
	}
	g := GoogleProvider("id", "secret")
	if missing := g.missingScopes(strings.Join(g.Scopes, " ")); len(missing) != 0 {
		t.Fatalf("google missing %v", missing)
	}
}

func TestConsentCompletedBySomeoneElseIsNotStoredUnderTheStartingTenant(t *testing.T) {
	f := newFixture(t)
	victim, _, _ := f.auth.AddTenant("victim")
	target, err := f.manager.Begin(f.tenant.ID, "google", "bait", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.manager.Finish(context.Background(), victim.ID, "google", stateOf(t, target), "code-1"); userMessage(err) == "" {
		t.Fatalf("a callback from another tenant's browser was accepted: %v", err)
	}
	for _, tenantID := range []string{f.tenant.ID, victim.ID} {
		if accounts, _ := f.manager.List(tenantID); len(accounts) != 0 {
			t.Fatalf("an account was stored: %+v", accounts)
		}
	}
	if atomic.LoadInt32(&f.issuer.refreshCalls) != 0 || f.issuer.lastForm != nil {
		t.Fatal("the code was exchanged although the callback was refused")
	}
}
