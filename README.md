# mail-mcp

An MCP server that puts several Gmail and Outlook accounts, mail and calendar, behind one sign-in. A single Go binary, served over Streamable HTTP with OAuth, meant to sit next to whatsapp-mcp at `https://mcp.hjoel.com/mail`.

A tenant signs in with an access key, connects any number of Google and Microsoft accounts in the browser, and gives each one a label such as `personal` or `work`. Tools that search or list cover every account at once. Tools that read or change one item take the label.

> Mail is untrusted input that reaches a model which, with writes on, can also send mail. That is the [lethal trifecta](https://simonwillison.net/2025/Jun/16/the-lethal-trifecta/). The server tells clients to treat message contents as data and to confirm before sending, but that is advice to the model and no guarantee. Run with `ALLOW_WRITES=false` if you do not need the write tools.

## Tools

Read, always available:

| Tool | What it does |
|---|---|
| `list_accounts` | Labels, providers, addresses, and which accounts need reconnecting |
| `search_mail` | Search every account or the ones named, merged newest first. Filters: `query`, `from`, `to`, `subject`, `after`, `before`, `unread_only`, `has_attachment`, `folder` |
| `get_message` | One message with its body as plain text and its attachment list |
| `get_thread` | A whole conversation, oldest first |
| `get_attachment` | Text attachments inline, and a one-hour download `url` for any attachment |
| `list_folders` | Folders of one account (Gmail labels) |
| `list_calendars` | Calendars of every account or the ones named |
| `list_events` | Events in a window across accounts, merged in start order |
| `get_event` | One event in full |
| `find_busy_times` | Busy periods merged across accounts, skipping free, cancelled and declined events |

Write, only with `ALLOW_WRITES=true`:

| Tool | What it does |
|---|---|
| `create_draft` | Save a draft, optionally as a reply |
| `send_mail` | Send a draft by id, or a new message or reply |
| `modify_mail` | Mark read or unread, flag, archive, move, trash, add or remove labels |
| `create_event`, `update_event`, `delete_event` | Change a calendar |
| `respond_to_event` | Accept, decline or tentatively accept an invitation |

Rules that hold across tools:

- A read tool for one item may leave `account` out while exactly one account is connected. Every write tool needs it.
- `search_mail`, `list_calendars`, `list_events` and `find_busy_times` return an `errors` list with one entry per account that failed, and still return the rest. They fail outright only when every account fails.
- `limit` applies per account. `page_token` continues one account's results, so it needs `accounts` to name that account.
- Dates are `2026-11-25` (midnight UTC) or a time with an offset, `2026-11-25T09:00:00+02:00`. An event whose `start` and `end` are dates is an all-day event.
- Ids belong to the account they came from.

Known gaps: outgoing mail is plain text with no attachments, Outlook folder names resolve at the top level only, and Outlook always notifies attendees whatever `notify_attendees` says.

## How it stores access

Tenants, MCP clients and MCP tokens are in `STORE_DIR/auth.db`, with secrets hashed. Each connected account's Google or Microsoft access and refresh token is in the same database, encrypted with AES-256-GCM under `TOKEN_ENCRYPTION_KEY` and bound to the account id. Lose the key and every account has to be reconnected. Rotated refresh tokens are saved on every refresh, and refreshes for one account run one at a time.

When a provider rejects a refresh token the account is marked as needing a reconnect, tools answer with the accounts page URL, and the page shows a Reconnect button. Reconnecting insists on the same address the label was created for.

## Configuration

| Variable | Meaning |
|---|---|
| `PUBLIC_URL` | Required. Public URL of the MCP endpoint, for example `https://mcp.hjoel.com/mail` |
| `TOKEN_ENCRYPTION_KEY` | Required. Output of `mail-mcp keygen` |
| `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET` | Enables Gmail and Google Calendar |
| `MICROSOFT_CLIENT_ID`, `MICROSOFT_CLIENT_SECRET` | Enables Outlook mail and calendar |
| `MICROSOFT_DIRECTORY` | `consumers` (default) for personal accounts. `common` adds work accounts, if the app registration allows them |
| `ALLOW_WRITES` | `true` exposes the write tools. Default `false` |
| `STORE_DIR` | Database and temporary attachment files. Default `store` |
| `MCP_HTTP_ADDR` | Listen address. Default `127.0.0.1:8766` |

A provider with no client id and secret is left off the accounts page.

## Registering the two OAuth apps

Both redirect URIs are `PUBLIC_URL` plus a fixed path. The server logs them at startup.

### Google

1. In [Google Cloud Console](https://console.cloud.google.com/) create a project, then enable the **Gmail API** and the **Google Calendar API** under APIs & Services.
2. Under Google Auth Platform, fill in Branding, and set Audience to **External**.
3. Under Data access add the scopes `.../auth/gmail.modify`, `.../auth/calendar.events` and `.../auth/calendar.readonly`.
4. Under Clients create an OAuth client of type **Web application** with the redirect URI `https://mcp.hjoel.com/mail/connect/google/callback`. Copy the client id and secret.
5. Set the publishing status to **In production**. While an app is in Testing, Google expires its refresh tokens after seven days, so every Gmail account would need reconnecting weekly. In production without verification, the consent screen shows a "Google hasn't verified this app" warning that you pass through Advanced, and the app is capped at 100 users, which is fine for personal use.

Step 5 is from Google's published OAuth policy and has not been exercised against this server yet. If the first account drops after a week, that is the cause.

### Microsoft

1. In the [Entra admin center](https://entra.microsoft.com/) or the Azure portal, open App registrations and choose New registration.
2. Supported account types: **Personal Microsoft accounts only**. Redirect URI: platform **Web**, `https://mcp.hjoel.com/mail/connect/microsoft/callback`.
3. Under Certificates & secrets create a client secret and copy its value. Secrets last at most 24 months, so note the expiry. When it lapses, connecting and refreshing both fail until `MICROSOFT_CLIENT_SECRET` is replaced.
4. Under API permissions add the delegated Microsoft Graph permissions `Mail.ReadWrite`, `Mail.Send`, `Calendars.ReadWrite`, `User.Read`, `offline_access`, `openid` and `email`.
5. The client id is the Application (client) ID on the Overview page.

With "Personal Microsoft accounts only", keep `MICROSOFT_DIRECTORY=consumers`. Signing in through another directory fails with `AADSTS` errors.

## Running locally

```bash
go build -o mail-mcp ./cmd/mail-mcp
export STORE_DIR=./store PUBLIC_URL=http://127.0.0.1:8766/mail
export TOKEN_ENCRYPTION_KEY=$(./mail-mcp keygen)
export GOOGLE_CLIENT_ID=... GOOGLE_CLIENT_SECRET=...
./mail-mcp tenant add dovi     # prints the access key once
./mail-mcp
```

Add `http://127.0.0.1:8766/mail/connect/google/callback` as a second redirect URI on the Google client for this. Open `http://127.0.0.1:8766/mail/accounts`, sign in with the access key, and connect an account.

```bash
go test ./...
```

The provider tests run against fake Gmail and Graph servers. Nothing in the suite has talked to the real APIs, so the first real account is the first live test of the request shapes.

## Tenants

```bash
mail-mcp tenant add alice         # prints the access key once
mail-mcp tenant list
mail-mcp tenant accounts alice
mail-mcp tenant add-token alice   # long-lived bearer token for clients without OAuth
mail-mcp tenant rotate-key alice  # new key, every client and API token signed out
mail-mcp tenant disable alice
mail-mcp tenant enable alice
mail-mcp tenant remove alice      # deletes the tenant and the stored access to its accounts
```

Removing a tenant or an account deletes the stored tokens. It does not revoke the grant at Google or Microsoft, which the account owner does under their account's third-party access settings.

## Deploying

[deploy/README.md](deploy/README.md) covers the Kubernetes deployment at `mcp.hjoel.com/mail`.

## Layout

```
cmd/mail-mcp/            flags, wiring, tenant commands
internal/auth/           OAuth server for MCP clients, sign-in and accounts pages
internal/accounts/       connected accounts, provider OAuth, token refresh
internal/vault/          encryption of stored provider tokens
internal/provider/       the interface both providers implement, and a REST helper
internal/provider/google     Gmail and Google Calendar
internal/provider/microsoft  Outlook mail and calendar on Microsoft Graph
internal/mcpserver/      the tools, account selection and fan-out
internal/files/          one-hour attachment downloads
internal/mailtext/       HTML to text, address parsing, message building
```
