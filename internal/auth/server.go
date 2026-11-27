package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
)

const (
	accessTTL   = time.Hour
	refreshTTL  = 60 * 24 * time.Hour
	codeTTL     = 10 * time.Minute
	pendingTTL  = 30 * time.Minute
	sessionTTL  = 30 * time.Minute
	cookieName  = "mail_session"
	maxBodySize = 64 << 10
)

type AccountStatus struct {
	ID             string
	Provider       string
	ProviderName   string
	Label          string
	Email          string
	NeedsReconnect bool
}

type ProviderOption struct {
	ID   string
	Name string
}

type Connector interface {
	Connected(tenantID string) bool
	Accounts(tenantID string) ([]AccountStatus, error)
	Providers() []ProviderOption
	Begin(tenantID, provider, label, reconnectAccountID string) (string, error)
	Finish(ctx context.Context, tenantID, provider, state, code string) error
	Remove(tenantID, accountID string) error
}

type Config struct {
	PublicURL string
	Store     *Store
	Connector Connector
	Logf      func(format string, args ...any)
}

type authRequest struct {
	clientID    string
	redirectURI string
	challenge   string
	state       string
	expires     time.Time
}

type authCode struct {
	authRequest
	tenantID string
}

type webSession struct {
	tenantID string
	request  *authRequest
	expires  time.Time
}

type Server struct {
	store     *Store
	connector Connector
	logf      func(format string, args ...any)
	issuer    string
	origin    string
	prefix    string
	secure    bool
	failures  *limiter
	signups   *limiter

	mu       sync.Mutex
	pending  map[string]authRequest
	codes    map[string]authCode
	sessions map[string]webSession
}

func NewServer(cfg Config) (*Server, error) {
	u, err := url.Parse(strings.TrimRight(cfg.PublicURL, "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, errors.New("PUBLIC_URL must be an absolute URL such as https://example.com/mail")
	}
	if u.Path == "" || u.Path == "/" {
		return nil, errors.New("PUBLIC_URL must include the MCP path, such as https://example.com/mail")
	}
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Server{
		store:     cfg.Store,
		connector: cfg.Connector,
		logf:      logf,
		issuer:    u.String(),
		origin:    u.Scheme + "://" + u.Host,
		prefix:    u.Path,
		secure:    u.Scheme == "https",
		failures:  newLimiter(20, 10*time.Minute),
		signups:   newLimiter(30, time.Hour),
		pending:   map[string]authRequest{},
		codes:     map[string]authCode{},
		sessions:  map[string]webSession{},
	}, nil
}

func (s *Server) Prefix() string { return s.prefix }

func (s *Server) PublicURL() string { return s.issuer }

func (s *Server) AccountsURL() string { return s.issuer + "/accounts" }

func (s *Server) Register(mux *http.ServeMux) {
	asMeta := http.HandlerFunc(s.authServerMetadata)
	prMeta := http.HandlerFunc(s.protectedResourceMetadata)
	mux.Handle("GET /.well-known/oauth-authorization-server"+s.prefix, asMeta)
	mux.Handle("GET /.well-known/openid-configuration"+s.prefix, asMeta)
	mux.Handle("GET "+s.prefix+"/.well-known/oauth-authorization-server", asMeta)
	mux.Handle("GET "+s.prefix+"/.well-known/openid-configuration", asMeta)
	mux.Handle("GET /.well-known/oauth-protected-resource"+s.prefix, prMeta)
	mux.Handle("GET "+s.prefix+"/.well-known/oauth-protected-resource", prMeta)

	mux.HandleFunc("POST "+s.prefix+"/oauth/register", s.register)
	mux.HandleFunc("GET "+s.prefix+"/oauth/authorize", s.authorize)
	mux.HandleFunc("POST "+s.prefix+"/oauth/authorize", s.authorizeSubmit)
	mux.HandleFunc("POST "+s.prefix+"/oauth/token", s.token)
	mux.HandleFunc("POST "+s.prefix+"/oauth/revoke", s.revoke)

	mux.HandleFunc("GET "+s.prefix+"/accounts", s.accountsPage)
	mux.HandleFunc("POST "+s.prefix+"/accounts", s.accountsLogin)
	mux.HandleFunc("POST "+s.prefix+"/accounts/connect", s.accountsConnect)
	mux.HandleFunc("POST "+s.prefix+"/accounts/remove", s.accountsRemove)
	mux.HandleFunc("GET "+s.prefix+"/accounts/continue", s.accountsContinue)
	mux.HandleFunc("GET "+s.prefix+"/connect/{provider}/callback", s.connectCallback)
}

func (s *Server) RequireToken(next http.Handler) http.Handler {
	return sdkauth.RequireBearerToken(s.verify, &sdkauth.RequireBearerTokenOptions{
		ResourceMetadataURL: s.origin + "/.well-known/oauth-protected-resource" + s.prefix,
	})(next)
}

func TenantFromContext(ctx context.Context) string {
	if info := sdkauth.TokenInfoFromContext(ctx); info != nil {
		return info.UserID
	}
	return ""
}

func (s *Server) verify(_ context.Context, token string, _ *http.Request) (*sdkauth.TokenInfo, error) {
	rec, err := s.store.LookupToken(token, "access")
	if err != nil {
		return nil, sdkauth.ErrInvalidToken
	}
	return &sdkauth.TokenInfo{UserID: rec.TenantID, Expiration: rec.Expires}, nil
}

func (s *Server) Sweep(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			s.mu.Lock()
			for k, v := range s.pending {
				if now.After(v.expires) {
					delete(s.pending, k)
				}
			}
			for k, v := range s.codes {
				if now.After(v.expires) {
					delete(s.codes, k)
				}
			}
			for k, v := range s.sessions {
				if now.After(v.expires) {
					delete(s.sessions, k)
				}
			}
			s.mu.Unlock()
			s.failures.sweep(now)
			s.signups.sweep(now)
			if err := s.store.PurgeExpired(); err != nil {
				s.logf("purge expired tokens: %v", err)
			}
		}
	}
}

func (s *Server) authServerMetadata(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         s.issuer,
		"authorization_endpoint":                         s.issuer + "/oauth/authorize",
		"token_endpoint":                                 s.issuer + "/oauth/token",
		"registration_endpoint":                          s.issuer + "/oauth/register",
		"revocation_endpoint":                            s.issuer + "/oauth/revoke",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none", "client_secret_post", "client_secret_basic"},
		"authorization_response_iss_parameter_supported": true,
	})
}

func (s *Server) protectedResourceMetadata(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 s.issuer,
		"authorization_servers":    []string{s.issuer},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "Mail and calendar",
	})
}

type clientMetadata struct {
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method,omitempty"`
	GrantTypes              []string `json:"grant_types,omitempty"`
	ResponseTypes           []string `json:"response_types,omitempty"`
	ClientName              string   `json:"client_name,omitempty"`
	ClientURI               string   `json:"client_uri,omitempty"`
	Scope                   string   `json:"scope,omitempty"`
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if !s.signups.allow(ip) {
		oauthError(w, http.StatusTooManyRequests, "slow_down", "too many registrations")
		return
	}
	s.signups.record(ip)

	var meta clientMetadata
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodySize)).Decode(&meta); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "body is not valid JSON")
		return
	}
	if len(meta.RedirectURIs) == 0 || len(meta.RedirectURIs) > 10 {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "between 1 and 10 redirect_uris are required")
		return
	}
	for _, uri := range meta.RedirectURIs {
		if !acceptableRedirect(uri) {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uri not allowed: "+uri)
			return
		}
	}
	switch meta.TokenEndpointAuthMethod {
	case "":
		meta.TokenEndpointAuthMethod = "client_secret_basic"
	case "none", "client_secret_post", "client_secret_basic":
	default:
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported token_endpoint_auth_method")
		return
	}
	meta.GrantTypes = []string{"authorization_code", "refresh_token"}
	meta.ResponseTypes = []string{"code"}

	clientID := NewSecret("wac_", 16)
	var secret, secretHash string
	if meta.TokenEndpointAuthMethod != "none" {
		secret = NewSecret("was_", 24)
		secretHash = Hash(secret)
	}
	raw, _ := json.Marshal(meta)
	if err := s.store.SaveClient(clientID, secretHash, string(raw)); err != nil {
		s.logf("save client: %v", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "")
		return
	}

	resp := map[string]any{
		"client_id":                  clientID,
		"client_id_issued_at":        time.Now().Unix(),
		"redirect_uris":              meta.RedirectURIs,
		"token_endpoint_auth_method": meta.TokenEndpointAuthMethod,
		"grant_types":                meta.GrantTypes,
		"response_types":             meta.ResponseTypes,
	}
	if meta.ClientName != "" {
		resp["client_name"] = meta.ClientName
	}
	if secret != "" {
		resp["client_secret"] = secret
		resp["client_secret_expires_at"] = 0
	}
	writeJSON(w, http.StatusCreated, resp)
}

func acceptableRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Fragment != "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return u.Host != ""
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return true
		}
		ip := net.ParseIP(host)
		return ip != nil && ip.IsLoopback()
	case "javascript", "data", "file", "vbscript", "blob":
		return false
	default:
		return true
	}
}

func (s *Server) loadClient(id string) (clientMetadata, string, error) {
	secretHash, raw, err := s.store.ClientMetadata(id)
	if err != nil {
		return clientMetadata{}, "", err
	}
	var meta clientMetadata
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		return clientMetadata{}, "", err
	}
	return meta, secretHash, nil
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	meta, _, err := s.loadClient(q.Get("client_id"))
	if err != nil {
		renderError(w, http.StatusBadRequest, "This app is not registered with the mail server. Remove the connector and add it again.")
		return
	}
	redirectURI := q.Get("redirect_uri")
	if redirectURI == "" && len(meta.RedirectURIs) == 1 {
		redirectURI = meta.RedirectURIs[0]
	}
	if !contains(meta.RedirectURIs, redirectURI) {
		renderError(w, http.StatusBadRequest, "The redirect address does not match the one this app registered.")
		return
	}
	if q.Get("response_type") != "code" {
		renderError(w, http.StatusBadRequest, "Only the authorization code flow is supported.")
		return
	}
	if q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256" {
		renderError(w, http.StatusBadRequest, "The app must use PKCE with S256.")
		return
	}
	if res := q.Get("resource"); res != "" && strings.TrimRight(res, "/") != s.issuer {
		renderError(w, http.StatusBadRequest, "The app asked for access to a different server.")
		return
	}

	id := NewSecret("", 16)
	s.mu.Lock()
	s.pending[id] = authRequest{
		clientID:    q.Get("client_id"),
		redirectURI: redirectURI,
		challenge:   q.Get("code_challenge"),
		state:       q.Get("state"),
		expires:     time.Now().Add(pendingTTL),
	}
	s.mu.Unlock()

	renderLogin(w, http.StatusOK, loginView{
		Action:     s.prefix + "/oauth/authorize",
		Request:    id,
		ClientName: meta.ClientName,
	})
}

func (s *Server) authorizeSubmit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	if err := r.ParseForm(); err != nil {
		renderError(w, http.StatusBadRequest, "The form could not be read.")
		return
	}
	id := r.PostForm.Get("request")
	s.mu.Lock()
	req, ok := s.pending[id]
	s.mu.Unlock()
	if !ok || time.Now().After(req.expires) {
		renderError(w, http.StatusBadRequest, "This sign-in has expired. Start the connection again from your app.")
		return
	}

	tenant, ok := s.checkKey(w, r, loginView{Action: s.prefix + "/oauth/authorize", Request: id})
	if !ok {
		return
	}

	s.mu.Lock()
	delete(s.pending, id)
	s.mu.Unlock()

	if s.connector.Connected(tenant.ID) {
		s.redirectWithCode(w, r, req, tenant.ID)
		return
	}
	s.startSession(w, tenant.ID, &req)
	http.Redirect(w, r, s.prefix+"/accounts", http.StatusSeeOther)
}

func (s *Server) checkKey(w http.ResponseWriter, r *http.Request, view loginView) (Tenant, bool) {
	ip := clientIP(r)
	if !s.failures.allow(ip) {
		view.Error = "Too many attempts. Wait a few minutes and try again."
		renderLogin(w, http.StatusTooManyRequests, view)
		return Tenant{}, false
	}
	tenant, err := s.store.TenantByKey(strings.TrimSpace(r.PostForm.Get("key")))
	if err != nil {
		s.failures.record(ip)
		s.logf("rejected access key from %s", ip)
		view.Error = "That access key is not valid."
		renderLogin(w, http.StatusUnauthorized, view)
		return Tenant{}, false
	}
	return tenant, true
}

func (s *Server) redirectWithCode(w http.ResponseWriter, r *http.Request, req authRequest, tenantID string) {
	code := NewSecret("", 24)
	req.expires = time.Now().Add(codeTTL)
	s.mu.Lock()
	s.codes[code] = authCode{authRequest: req, tenantID: tenantID}
	s.mu.Unlock()

	target, _ := url.Parse(req.redirectURI)
	q := target.Query()
	q.Set("code", code)
	if req.state != "" {
		q.Set("state", req.state)
	}
	q.Set("iss", s.issuer)
	target.RawQuery = q.Encode()
	http.Redirect(w, r, target.String(), http.StatusSeeOther)
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "")
		return
	}
	clientID, ok := s.authenticateClient(w, r)
	if !ok {
		return
	}

	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		code := r.PostForm.Get("code")
		s.mu.Lock()
		ac, found := s.codes[code]
		delete(s.codes, code)
		s.mu.Unlock()
		if !found || time.Now().After(ac.expires) || ac.clientID != clientID {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "unknown or expired code")
			return
		}
		if uri := r.PostForm.Get("redirect_uri"); uri != "" && uri != ac.redirectURI {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri mismatch")
			return
		}
		if !pkceMatches(r.PostForm.Get("code_verifier"), ac.challenge) {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "code_verifier does not match")
			return
		}
		s.issueTokens(w, ac.tenantID, clientID)

	case "refresh_token":
		rec, err := s.store.ConsumeToken(r.PostForm.Get("refresh_token"), "refresh")
		if err != nil || rec.ClientID != clientID {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "unknown or expired refresh token")
			return
		}
		s.issueTokens(w, rec.TenantID, clientID)

	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "")
	}
}

func (s *Server) authenticateClient(w http.ResponseWriter, r *http.Request) (string, bool) {
	clientID, secret, basic := r.BasicAuth()
	if basic {
		clientID, _ = url.QueryUnescape(clientID)
		secret, _ = url.QueryUnescape(secret)
	} else {
		clientID = r.PostForm.Get("client_id")
		secret = r.PostForm.Get("client_secret")
	}
	_, secretHash, err := s.loadClient(clientID)
	if err != nil {
		oauthError(w, http.StatusUnauthorized, "invalid_client", "")
		return "", false
	}
	if secretHash != "" && subtle.ConstantTimeCompare([]byte(Hash(secret)), []byte(secretHash)) != 1 {
		oauthError(w, http.StatusUnauthorized, "invalid_client", "")
		return "", false
	}
	return clientID, true
}

func pkceMatches(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}

func (s *Server) issueTokens(w http.ResponseWriter, tenantID, clientID string) {
	access := NewSecret("wat_", 32)
	refresh := NewSecret("war_", 32)
	now := time.Now()
	if err := s.store.SaveToken(access, "access", tenantID, clientID, now.Add(accessTTL)); err != nil {
		s.logf("save access token: %v", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "")
		return
	}
	if err := s.store.SaveToken(refresh, "refresh", tenantID, clientID, now.Add(refreshTTL)); err != nil {
		s.logf("save refresh token: %v", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(accessTTL.Seconds()),
		"refresh_token": refresh,
	})
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "")
		return
	}
	if _, ok := s.authenticateClient(w, r); !ok {
		return
	}
	if err := s.store.DeleteToken(r.PostForm.Get("token")); err != nil {
		s.logf("revoke token: %v", err)
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) startSession(w http.ResponseWriter, tenantID string, req *authRequest) {
	id := NewSecret("", 24)
	s.mu.Lock()
	s.sessions[id] = webSession{tenantID: tenantID, request: req, expires: time.Now().Add(sessionTTL)}
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    id,
		Path:     s.prefix,
		MaxAge:   int(sessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   s.secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) session(r *http.Request) (string, webSession, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return "", webSession{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[c.Value]
	if !ok || time.Now().After(sess.expires) {
		return "", webSession{}, false
	}
	return c.Value, sess, true
}

func (s *Server) sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return true
	case "":
	default:
		return false
	}
	origin := r.Header.Get("Origin")
	return origin == "" || origin == s.origin
}

func (s *Server) accountsPage(w http.ResponseWriter, r *http.Request) {
	_, sess, ok := s.session(r)
	if !ok {
		renderLogin(w, http.StatusOK, loginView{Action: s.prefix + "/accounts"})
		return
	}
	s.renderAccounts(w, http.StatusOK, sess, r.URL.Query().Get("notice"), "")
}

var notices = map[string]string{
	"connected": "The account is connected.",
	"removed":   "The account was removed.",
}

func (s *Server) renderAccounts(w http.ResponseWriter, status int, sess webSession, notice, problem string) {
	accounts, err := s.connector.Accounts(sess.tenantID)
	if err != nil {
		s.logf("list accounts: %v", err)
		renderError(w, http.StatusInternalServerError, "The accounts could not be listed.")
		return
	}
	view := accountsView{
		Base:      s.prefix,
		Accounts:  accounts,
		Providers: s.connector.Providers(),
		Notice:    notices[notice],
		Error:     problem,
	}
	if sess.request != nil && len(accounts) > 0 {
		view.Continue = s.prefix + "/accounts/continue"
	}
	renderAccounts(w, status, view)
}

func (s *Server) accountsLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	if err := r.ParseForm(); err != nil || !s.sameOrigin(r) {
		renderError(w, http.StatusBadRequest, "The form could not be read.")
		return
	}
	tenant, ok := s.checkKey(w, r, loginView{Action: s.prefix + "/accounts"})
	if !ok {
		return
	}
	s.startSession(w, tenant.ID, nil)
	http.Redirect(w, r, s.prefix+"/accounts", http.StatusSeeOther)
}

func (s *Server) sessionForm(w http.ResponseWriter, r *http.Request) (webSession, bool) {
	_, sess, ok := s.session(r)
	if !ok || !s.sameOrigin(r) {
		http.Redirect(w, r, s.prefix+"/accounts", http.StatusSeeOther)
		return webSession{}, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	if err := r.ParseForm(); err != nil {
		renderError(w, http.StatusBadRequest, "The form could not be read.")
		return webSession{}, false
	}
	return sess, true
}

func (s *Server) accountsConnect(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.sessionForm(w, r)
	if !ok {
		return
	}
	target, err := s.connector.Begin(sess.tenantID, r.PostForm.Get("provider"), r.PostForm.Get("label"), r.PostForm.Get("account"))
	if err != nil {
		s.renderAccounts(w, http.StatusBadRequest, sess, "", sentence(err))
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) accountsRemove(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.sessionForm(w, r)
	if !ok {
		return
	}
	if err := s.connector.Remove(sess.tenantID, r.PostForm.Get("account")); err != nil {
		s.renderAccounts(w, http.StatusBadRequest, sess, "", "That account could not be removed.")
		return
	}
	http.Redirect(w, r, s.prefix+"/accounts?notice=removed", http.StatusSeeOther)
}

func (s *Server) connectCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if denied := q.Get("error"); denied != "" {
		s.logf("provider refused the connection: %s", denied)
		renderResult(w, http.StatusBadRequest, resultView{Base: s.prefix, Error: "The account was not connected because the provider reported: " + denied + "."})
		return
	}
	_, sess, ok := s.session(r)
	if !ok {
		renderResult(w, http.StatusUnauthorized, resultView{Base: s.prefix, Error: "The account was not connected because this browser is not signed in here. Sign in on the accounts page and connect the account again."})
		return
	}
	if err := s.connector.Finish(r.Context(), sess.tenantID, r.PathValue("provider"), q.Get("state"), q.Get("code")); err != nil {
		s.logf("finish connecting: %v", err)
		renderResult(w, http.StatusBadRequest, resultView{Base: s.prefix, Error: sentence(err)})
		return
	}
	http.Redirect(w, r, s.prefix+"/accounts?notice=connected", http.StatusSeeOther)
}

type UserError string

func (e UserError) Error() string { return string(e) }

func sentence(err error) string {
	var shown UserError
	if !errors.As(err, &shown) || shown == "" {
		return "That did not work. Try again."
	}
	text := string(shown)
	text = strings.ToUpper(text[:1]) + text[1:]
	if !strings.HasSuffix(text, ".") {
		text += "."
	}
	return text
}

func (s *Server) accountsContinue(w http.ResponseWriter, r *http.Request) {
	id, sess, ok := s.session(r)
	if !ok || sess.request == nil {
		renderError(w, http.StatusBadRequest, "This sign-in has expired. Start the connection again from your app.")
		return
	}
	if !s.connector.Connected(sess.tenantID) {
		http.Redirect(w, r, s.prefix+"/accounts", http.StatusSeeOther)
		return
	}
	s.mu.Lock()
	pending := *sess.request
	sess.request = nil
	s.sessions[id] = sess
	s.mu.Unlock()
	s.redirectWithCode(w, r, pending, sess.tenantID)
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		return strings.TrimSpace(parts[len(parts)-1])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	body := map[string]string{"error": code}
	if desc != "" {
		body["error_description"] = desc
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, body)
}

type limiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	hits   map[string][]time.Time
}

func newLimiter(max int, window time.Duration) *limiter {
	return &limiter{max: max, window: window, hits: map[string][]time.Time{}}
}

func (l *limiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recent(key, time.Now())) < l.max
}

func (l *limiter) record(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.hits[key] = append(l.recent(key, now), now)
}

func (l *limiter) recent(key string, now time.Time) []time.Time {
	kept := l.hits[key][:0]
	for _, t := range l.hits[key] {
		if now.Sub(t) < l.window {
			kept = append(kept, t)
		}
	}
	l.hits[key] = kept
	return kept
}

func (l *limiter) sweep(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k := range l.hits {
		if len(l.recent(k, now)) == 0 {
			delete(l.hits, k)
		}
	}
}
