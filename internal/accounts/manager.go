package accounts

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dovijoel/mail-mcp/internal/auth"
)

const (
	connectTTL    = 10 * time.Minute
	refreshMargin = 2 * time.Minute
)

type pendingConnect struct {
	tenantID  string
	provider  string
	label     string
	accountID string
	verifier  string
	expires   time.Time
}

type Manager struct {
	store      *Store
	publicURL  string
	httpClient *http.Client
	logf       func(format string, args ...any)
	now        func() time.Time

	providers map[string]OAuthProvider
	order     []string

	mu      sync.Mutex
	pending map[string]pendingConnect
	locks   map[string]*sync.Mutex
}

type Options struct {
	Store      *Store
	PublicURL  string
	Providers  []OAuthProvider
	HTTPClient *http.Client
	Logf       func(format string, args ...any)
}

func NewManager(opts Options) *Manager {
	m := &Manager{
		store:      opts.Store,
		publicURL:  strings.TrimRight(opts.PublicURL, "/"),
		httpClient: opts.HTTPClient,
		logf:       opts.Logf,
		now:        time.Now,
		providers:  map[string]OAuthProvider{},
		pending:    map[string]pendingConnect{},
		locks:      map[string]*sync.Mutex{},
	}
	if m.httpClient == nil {
		m.httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	if m.logf == nil {
		m.logf = func(string, ...any) {}
	}
	for _, p := range opts.Providers {
		if p.ClientID == "" || p.ClientSecret == "" {
			continue
		}
		m.providers[p.ID] = p
		m.order = append(m.order, p.ID)
	}
	return m
}

func (m *Manager) RedirectURL(provider string) string {
	return m.publicURL + "/connect/" + provider + "/callback"
}

func (m *Manager) AccountsURL() string { return m.publicURL + "/accounts" }

func (m *Manager) Providers() []auth.ProviderOption {
	out := make([]auth.ProviderOption, 0, len(m.order))
	for _, id := range m.order {
		out = append(out, auth.ProviderOption{ID: id, Name: m.providers[id].Name})
	}
	return out
}

func (m *Manager) providerName(id string) string {
	if p, ok := m.providers[id]; ok {
		return p.Name
	}
	return id
}

func (m *Manager) List(tenantID string) ([]Account, error) {
	return m.store.List(tenantID)
}

func (m *Manager) Connected(tenantID string) bool {
	accounts, err := m.store.List(tenantID)
	return err == nil && len(accounts) > 0
}

func (m *Manager) Accounts(tenantID string) ([]auth.AccountStatus, error) {
	accounts, err := m.store.List(tenantID)
	if err != nil {
		return nil, err
	}
	out := make([]auth.AccountStatus, 0, len(accounts))
	for _, a := range accounts {
		out = append(out, auth.AccountStatus{
			ID:             a.ID,
			Provider:       a.Provider,
			ProviderName:   m.providerName(a.Provider),
			Label:          a.Label,
			Email:          a.Email,
			NeedsReconnect: a.Status == StatusNeedsReconnect,
		})
	}
	return out, nil
}

func (m *Manager) Begin(tenantID, providerID, label, reconnectAccountID string) (string, error) {
	provider, ok := m.providers[providerID]
	if !ok {
		return "", auth.UserError("that provider is not configured on this server")
	}
	existing, err := m.store.List(tenantID)
	if err != nil {
		return "", err
	}
	connect := pendingConnect{tenantID: tenantID, provider: providerID, verifier: auth.NewSecret("", 32), expires: m.now().Add(connectTTL)}
	loginHint := ""
	if reconnectAccountID != "" {
		account, err := m.store.Get(tenantID, reconnectAccountID)
		if err != nil || account.Provider != providerID {
			return "", auth.UserError("that account cannot be reconnected")
		}
		connect.accountID, connect.label, loginHint = account.ID, account.Label, account.Email
	} else {
		connect.label = NormalizeLabel(label)
		if !ValidLabel(connect.label) {
			return "", auth.UserError("a label is 1 to 32 letters, digits or hyphens, starting with a letter or digit")
		}
		if len(existing) >= MaxPerTenant {
			return "", auth.UserError(fmt.Sprintf("a sign-in can hold at most %d accounts", MaxPerTenant))
		}
		for _, a := range existing {
			if a.Label == connect.label {
				return "", auth.UserError("an account with that label already exists")
			}
		}
	}

	state := auth.NewSecret("", 24)
	m.mu.Lock()
	m.sweepLocked()
	m.pending[state] = connect
	m.mu.Unlock()
	return provider.authorizeURL(m.RedirectURL(providerID), state, connect.verifier, loginHint), nil
}

func (m *Manager) sweepLocked() {
	now := m.now()
	for state, c := range m.pending {
		if now.After(c.expires) {
			delete(m.pending, state)
		}
	}
}

func (m *Manager) takePending(state string) (pendingConnect, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	connect, ok := m.pending[state]
	delete(m.pending, state)
	if !ok || m.now().After(connect.expires) {
		return pendingConnect{}, false
	}
	return connect, true
}

func (m *Manager) Finish(ctx context.Context, tenantID, providerID, state, code string) error {
	connect, ok := m.takePending(state)
	if !ok || connect.tenantID != tenantID || connect.provider != providerID || code == "" {
		return auth.UserError("this connection attempt has expired, so start it again from the accounts page")
	}
	provider := m.providers[providerID]
	response, err := provider.exchange(ctx, m.httpClient, m.RedirectURL(providerID), code, connect.verifier)
	if err != nil {
		return err
	}
	if missing := provider.missingScopes(response.Scope); len(missing) > 0 {
		return auth.UserError(fmt.Sprintf("%s did not grant every permission this server needs, so connect again and allow all of them", provider.Name))
	}
	if response.RefreshToken == "" {
		return auth.UserError(fmt.Sprintf("%s did not grant ongoing access, so connect again and approve the request in full", provider.Name))
	}
	email := emailFromIDToken(response.IDToken)
	if email == "" {
		return auth.UserError(fmt.Sprintf("%s did not say which address was connected", provider.Name))
	}
	token := response.token("", m.now())

	if connect.accountID != "" {
		return m.finishReconnect(connect, email, token)
	}
	existing, err := m.store.List(connect.tenantID)
	if err != nil {
		return err
	}
	for _, a := range existing {
		if a.Provider == providerID && a.Email == email {
			return auth.UserError(fmt.Sprintf("%s is already connected under the label %s", email, a.Label))
		}
		if a.Label == connect.label {
			return auth.UserError("an account with that label already exists")
		}
	}
	if _, err := m.store.Add(Account{TenantID: connect.tenantID, Provider: providerID, Label: connect.label, Email: email}, token); err != nil {
		return err
	}
	m.logf("connected %s account %s", provider.Name, connect.label)
	return nil
}

func (m *Manager) finishReconnect(connect pendingConnect, email string, token Token) error {
	account, err := m.store.Get(connect.tenantID, connect.accountID)
	if err != nil {
		return auth.UserError("that account no longer exists")
	}
	if account.Email != email {
		return auth.UserError(fmt.Sprintf("the label %s belongs to %s, but the sign-in was for %s", account.Label, account.Email, email))
	}
	lock := m.lockFor(account.ID)
	lock.Lock()
	defer lock.Unlock()
	return m.store.SaveToken(account.ID, token)
}

func (m *Manager) Remove(tenantID, accountID string) error {
	return m.store.Remove(tenantID, accountID)
}

func (m *Manager) lockFor(accountID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	lock, ok := m.locks[accountID]
	if !ok {
		lock = &sync.Mutex{}
		m.locks[accountID] = lock
	}
	return lock
}

type ReconnectError struct {
	Label       string
	AccountsURL string
}

func (e ReconnectError) Error() string {
	return fmt.Sprintf("the account %q has lost its access and must be reconnected by the user at %s", e.Label, e.AccountsURL)
}

func (m *Manager) AccessToken(ctx context.Context, account Account, rejected string) (string, error) {
	provider, ok := m.providers[account.Provider]
	if !ok {
		return "", fmt.Errorf("the provider %q of account %q is not configured on this server", account.Provider, account.Label)
	}
	lock := m.lockFor(account.ID)
	lock.Lock()
	defer lock.Unlock()

	token, err := m.store.Token(account.ID)
	if err != nil {
		return "", err
	}
	fresh := token.Access != "" && token.Access != rejected && m.now().Add(refreshMargin).Before(token.Expiry)
	if fresh {
		return token.Access, nil
	}
	response, err := provider.refresh(ctx, m.httpClient, token.Refresh)
	if errors.Is(err, ErrGrantRevoked) {
		if statusErr := m.store.SetStatus(account.ID, StatusNeedsReconnect); statusErr != nil {
			m.logf("mark %s for reconnect: %v", account.Label, statusErr)
		}
		return "", ReconnectError{Label: account.Label, AccountsURL: m.AccountsURL()}
	}
	if err != nil {
		return "", err
	}
	renewed := response.token(token.Refresh, m.now())
	if err := m.store.SaveToken(account.ID, renewed); err != nil {
		return "", err
	}
	return renewed.Access, nil
}

func (m *Manager) HTTPClient(account Account) *http.Client {
	return &http.Client{
		Timeout:   60 * time.Second,
		Transport: &transport{manager: m, account: account, base: m.httpClient.Transport},
	}
}

type transport struct {
	manager *Manager
	account Account
	base    http.RoundTripper
}

func (t *transport) roundTripper() http.RoundTripper {
	if t.base != nil {
		return t.base
	}
	return http.DefaultTransport
}

func (t *transport) send(req *http.Request, rejected string) (*http.Response, string, error) {
	token, err := t.manager.AccessToken(req.Context(), t.account, rejected)
	if err != nil {
		return nil, "", err
	}
	attempt := req.Clone(req.Context())
	if req.Body != nil && req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, "", err
		}
		attempt.Body = body
	}
	attempt.Header.Set("Authorization", "Bearer "+token)
	resp, err := t.roundTripper().RoundTrip(attempt)
	return resp, token, err
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, token, err := t.send(req, "")
	if err != nil {
		return nil, err
	}
	replayable := req.Body == nil || req.GetBody != nil
	if resp.StatusCode != http.StatusUnauthorized || !replayable {
		return resp, nil
	}
	resp.Body.Close()
	resp, _, err = t.send(req, token)
	return resp, err
}
