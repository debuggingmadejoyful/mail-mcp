package accounts

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type OAuthProvider struct {
	ID             string
	Name           string
	ClientID       string
	ClientSecret   string
	AuthURL        string
	TokenURL       string
	Scopes         []string
	RequiredScopes []string
	ScopePrefix    string
	AuthParams     map[string]string
}

var ErrGrantRevoked = errors.New("the provider no longer accepts the stored access for this account")

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	IDToken      string `json:"id_token"`
	Error        string `json:"error"`
	Description  string `json:"error_description"`
}

func GoogleProvider(clientID, clientSecret string) OAuthProvider {
	const (
		gmail          = "https://www.googleapis.com/auth/gmail.modify"
		calendarEvents = "https://www.googleapis.com/auth/calendar.events"
		calendarRead   = "https://www.googleapis.com/auth/calendar.readonly"
	)
	return OAuthProvider{
		ID:             "google",
		Name:           "Gmail",
		ClientID:       clientID,
		ClientSecret:   clientSecret,
		AuthURL:        "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:       "https://oauth2.googleapis.com/token",
		Scopes:         []string{"openid", "email", gmail, calendarEvents, calendarRead},
		RequiredScopes: []string{gmail, calendarEvents, calendarRead},
		AuthParams:     map[string]string{"access_type": "offline", "prompt": "consent", "include_granted_scopes": "false"},
	}
}

func MicrosoftProvider(clientID, clientSecret, directory string) OAuthProvider {
	if directory == "" {
		directory = "consumers"
	}
	base := "https://login.microsoftonline.com/" + url.PathEscape(directory) + "/oauth2/v2.0"
	api := []string{"Mail.ReadWrite", "Mail.Send", "Calendars.ReadWrite"}
	return OAuthProvider{
		ID:             "microsoft",
		Name:           "Outlook",
		ClientID:       clientID,
		ClientSecret:   clientSecret,
		AuthURL:        base + "/authorize",
		TokenURL:       base + "/token",
		Scopes:         append([]string{"openid", "email", "offline_access", "User.Read"}, api...),
		RequiredScopes: api,
		ScopePrefix:    "https://graph.microsoft.com/",
		AuthParams:     map[string]string{"prompt": "select_account"},
	}
}

func (p OAuthProvider) authorizeURL(redirectURL, state, verifier, loginHint string) string {
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"client_id":             {p.ClientID},
		"redirect_uri":          {redirectURL},
		"response_type":         {"code"},
		"scope":                 {strings.Join(p.Scopes, " ")},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	for k, v := range p.AuthParams {
		q.Set(k, v)
	}
	if loginHint != "" {
		q.Set("login_hint", loginHint)
	}
	return p.AuthURL + "?" + q.Encode()
}

func (p OAuthProvider) post(ctx context.Context, client *http.Client, form url.Values) (tokenResponse, error) {
	form.Set("client_id", p.ClientID)
	form.Set("client_secret", p.ClientSecret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return tokenResponse{}, fmt.Errorf("reach the %s token endpoint: %w", p.Name, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return tokenResponse{}, err
	}
	var out tokenResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return tokenResponse{}, fmt.Errorf("%s token endpoint answered %d with an unreadable body", p.Name, resp.StatusCode)
	}
	if out.Error == "invalid_grant" {
		return tokenResponse{}, fmt.Errorf("%w: %s", ErrGrantRevoked, out.Description)
	}
	if resp.StatusCode != http.StatusOK || out.Error != "" || out.AccessToken == "" {
		return tokenResponse{}, fmt.Errorf("%s token endpoint answered %d %s: %s", p.Name, resp.StatusCode, out.Error, out.Description)
	}
	return out, nil
}

func (p OAuthProvider) exchange(ctx context.Context, client *http.Client, redirectURL, code, verifier string) (tokenResponse, error) {
	return p.post(ctx, client, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURL},
		"code_verifier": {verifier},
	})
}

func (p OAuthProvider) refresh(ctx context.Context, client *http.Client, refreshToken string) (tokenResponse, error) {
	return p.post(ctx, client, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	})
}

func (p OAuthProvider) missingScopes(granted string) []string {
	if strings.TrimSpace(granted) == "" {
		return nil
	}
	have := map[string]bool{}
	for _, scope := range strings.Fields(granted) {
		have[strings.ToLower(strings.TrimPrefix(scope, p.ScopePrefix))] = true
	}
	var missing []string
	for _, scope := range p.RequiredScopes {
		if !have[strings.ToLower(scope)] {
			missing = append(missing, scope)
		}
	}
	return missing
}

func (r tokenResponse) token(previousRefresh string, now time.Time) Token {
	refresh := r.RefreshToken
	if refresh == "" {
		refresh = previousRefresh
	}
	lifetime := time.Duration(r.ExpiresIn) * time.Second
	if lifetime <= 0 {
		lifetime = time.Hour
	}
	return Token{Access: r.AccessToken, Refresh: refresh, Expiry: now.Add(lifetime)}
}

func emailFromIDToken(idToken string) string {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		Email             string `json:"email"`
		PreferredUsername string `json:"preferred_username"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	email := claims.Email
	if email == "" && strings.Contains(claims.PreferredUsername, "@") {
		email = claims.PreferredUsername
	}
	return strings.ToLower(strings.TrimSpace(email))
}
