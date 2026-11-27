package auth

import (
	"html/template"
	"net/http"
)

type loginView struct {
	Action     string
	Request    string
	ClientName string
	Error      string
}

type accountsView struct {
	Base      string
	Accounts  []AccountStatus
	Providers []ProviderOption
	Notice    string
	Error     string
	Continue  string
}

type resultView struct {
	Base  string
	Error string
}

const pageStyle = `
:root { color-scheme: light dark; --bg: #f5f6f8; --card: #fff; --fg: #1b1e24; --muted: #5c6370; --accent: #2456c9; --err: #b3261e; --ok: #1f7a4d; --line: #d8dce3; }
@media (prefers-color-scheme: dark) { :root { --bg: #111318; --card: #1a1d24; --fg: #e6e9ef; --muted: #9aa1ad; --accent: #7aa2ff; --err: #f2b8b5; --ok: #4cc38a; --line: #2b303a; } }
* { box-sizing: border-box; }
body { margin: 0; background: var(--bg); color: var(--fg); font: 16px/1.5 system-ui, sans-serif; display: flex; min-height: 100vh; align-items: center; justify-content: center; padding: 16px; }
main { background: var(--card); border: 1px solid var(--line); border-radius: 12px; padding: 28px; width: 100%; max-width: 460px; }
h1 { font-size: 1.25rem; margin: 0 0 8px; }
h2 { font-size: 1rem; margin: 0 0 8px; }
p { color: var(--muted); margin: 0 0 16px; }
label { display: block; font-weight: 600; margin-bottom: 6px; }
input, select { width: 100%; padding: 10px 12px; border: 1px solid var(--line); border-radius: 8px; background: transparent; color: inherit; font: inherit; margin-bottom: 12px; }
button, a.button { display: block; width: 100%; padding: 10px 12px; border: 0; border-radius: 8px; background: var(--accent); color: #fff; font: inherit; font-weight: 600; cursor: pointer; text-align: center; text-decoration: none; }
button.secondary { background: transparent; color: var(--accent); border: 1px solid var(--line); margin-top: 8px; }
button.danger { background: var(--err); color: var(--card); }
.error { color: var(--err); }
.notice { color: var(--ok); }
.account { border: 1px solid var(--line); border-radius: 8px; padding: 12px 14px; margin-bottom: 12px; }
.account .name { font-weight: 600; }
.account .detail { color: var(--muted); display: block; overflow-wrap: anywhere; }
.account .warn { color: var(--err); display: block; }
.account details { margin-top: 8px; }
.account summary { color: var(--muted); cursor: pointer; }
hr { border: 0; border-top: 1px solid var(--line); margin: 20px 0; }
`

var loginTmpl = template.Must(template.New("login").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Mail MCP sign-in</title><style>` + pageStyle + `</style></head>
<body><main>
<h1>Sign in to Mail MCP</h1>
{{if .ClientName}}<p>{{.ClientName}} is asking to use your mail and calendars.</p>{{else}}<p>Enter the access key you were given.</p>{{end}}
{{if .Error}}<p class="error">{{.Error}}</p>{{end}}
<form method="post" action="{{.Action}}">
{{if .Request}}<input type="hidden" name="request" value="{{.Request}}">{{end}}
<label for="key">Access key</label>
<input id="key" name="key" type="password" autocomplete="current-password" required autofocus>
<button type="submit">Continue</button>
</form>
</main></body></html>`))

var accountsTmpl = template.Must(template.New("accounts").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Mail accounts</title><style>` + pageStyle + `</style></head>
<body><main>
<h1>Mail and calendar accounts</h1>
{{if .Accounts}}<p>Each account has a label, which is how your assistant tells them apart.</p>{{else}}<p>No account is connected yet. Give the first one a label, such as personal or work.</p>{{end}}
{{if .Notice}}<p class="notice">{{.Notice}}</p>{{end}}
{{if .Error}}<p class="error">{{.Error}}</p>{{end}}
{{range .Accounts}}<div class="account">
<span class="name">{{.Label}}</span>
<span class="detail">{{.ProviderName}}, {{.Email}}</span>
{{if .NeedsReconnect}}<span class="warn">Access was revoked or has expired.</span>
<form method="post" action="{{$.Base}}/accounts/connect">
<input type="hidden" name="provider" value="{{.Provider}}">
<input type="hidden" name="account" value="{{.ID}}">
<button type="submit">Reconnect</button>
</form>{{end}}
<details><summary>Remove</summary>
<form method="post" action="{{$.Base}}/accounts/remove">
<input type="hidden" name="account" value="{{.ID}}">
<p>This deletes the stored access for {{.Label}}. Nothing in the mailbox changes.</p>
<button class="danger" type="submit">Remove {{.Label}}</button>
</form></details>
</div>{{end}}
{{if .Continue}}<a class="button" href="{{.Continue}}">Continue to your app</a><hr>{{end}}
{{if .Providers}}<form method="post" action="{{.Base}}/accounts/connect">
<h2>Connect an account</h2>
<label for="label">Label</label>
<input id="label" name="label" type="text" placeholder="personal" pattern="[A-Za-z0-9][A-Za-z0-9-]{0,31}" maxlength="32" autocapitalize="none" autocomplete="off" required>
{{range $i, $p := .Providers}}<button {{if $i}}class="secondary" {{end}}type="submit" name="provider" value="{{$p.ID}}">Connect {{$p.Name}}</button>
{{end}}</form>{{else}}<p class="error">No mail provider is configured on this server.</p>{{end}}
</main></body></html>`))

var resultTmpl = template.Must(template.New("result").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Mail MCP</title><style>` + pageStyle + `</style></head>
<body><main><h1>The account was not connected</h1><p class="error">{{.Error}}</p>
<a class="button" href="{{.Base}}/accounts">Back to accounts</a></main></body></html>`))

var errorTmpl = template.Must(template.New("error").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Mail MCP</title><style>` + pageStyle + `</style></head>
<body><main><h1>Something went wrong</h1><p class="error">{{.}}</p></main></body></html>`))

func pageHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Content-Type-Options", "nosniff")
}

func renderLogin(w http.ResponseWriter, status int, v loginView) {
	pageHeaders(w)
	w.WriteHeader(status)
	_ = loginTmpl.Execute(w, v)
}

func renderAccounts(w http.ResponseWriter, status int, v accountsView) {
	pageHeaders(w)
	w.WriteHeader(status)
	_ = accountsTmpl.Execute(w, v)
}

func renderResult(w http.ResponseWriter, status int, v resultView) {
	pageHeaders(w)
	w.WriteHeader(status)
	_ = resultTmpl.Execute(w, v)
}

func renderError(w http.ResponseWriter, status int, msg string) {
	pageHeaders(w)
	w.WriteHeader(status)
	_ = errorTmpl.Execute(w, msg)
}
