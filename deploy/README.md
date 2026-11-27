# Deploying to mcp.hjoel.com/mail

Same k3s cluster as xpm-mcp and whatsapp-mcp: Traefik ingress, cert-manager `letsencrypt-production`, local-path storage. Kubeconfig is `~/.kube/config_npo`.

```bash
export KUBECONFIG=~/.kube/config_npo
```

The namespace is `mail-mcp`. The existing `mail` namespace is the Stalwart mail server and is unrelated.

Traefik routes `/mail` and the three `/.well-known/*/mail` discovery paths to this service. Everything else on the host stays where it is.

## Once, per cluster

```bash
kubectl apply -f deploy/namespace.yaml

kubectl get secret registry-credentials -n xpm-mcp -o yaml \
  | sed -e 's/namespace: xpm-mcp/namespace: mail-mcp/' -e '/resourceVersion:/d' -e '/uid:/d' -e '/creationTimestamp:/d' \
  | kubectl apply -n mail-mcp -f -

kubectl apply -f deploy/pvc.yaml
```

Register the Google and Microsoft apps as the top-level README describes, then keep the secrets in `~/.config/secrets/mail-mcp.env`:

```bash
TOKEN_ENCRYPTION_KEY=...        # go run ./cmd/mail-mcp keygen
GOOGLE_CLIENT_ID=...
GOOGLE_CLIENT_SECRET=...
MICROSOFT_CLIENT_ID=...
MICROSOFT_CLIENT_SECRET=...
```

```bash
kubectl -n mail-mcp create secret generic mail-mcp-secrets \
  --from-env-file="$HOME/.config/secrets/mail-mcp.env" \
  --dry-run=client -o yaml | kubectl apply -f -
```

Generate `TOKEN_ENCRYPTION_KEY` once and keep it. Changing it makes every stored provider token unreadable, and each account then has to be reconnected.

## Each release

```bash
SHA=$(git rev-parse --short HEAD)
docker build -t ghcr.io/dovijoel/mail-mcp:$SHA .
docker push ghcr.io/dovijoel/mail-mcp:$SHA

sed "s|PLACEHOLDER|$SHA|" deploy/deployment.yaml | kubectl apply -f -
kubectl apply -f deploy/service.yaml -f deploy/ingress.yaml
kubectl rollout status deploy/mail-mcp -n mail-mcp
```

After changing the secret, restart the pod so it reads the new values:

```bash
kubectl -n mail-mcp rollout restart deploy/mail-mcp
```

`deploy/deployment.yaml` sets `ALLOW_WRITES=true`, so the tools that send mail and change mail and calendars are exposed to every tenant. Set it to `"false"` for a read-only server.

## Tenants

```bash
mm() { kubectl -n mail-mcp exec deploy/mail-mcp -- mail-mcp tenant "$@"; }

mm add dovi            # prints the access key once
mm list
mm accounts dovi
mm add-token dovi      # long-lived bearer token for clients without OAuth
mm rotate-key dovi
mm remove dovi
```

## Connecting accounts and clients

Open `https://mcp.hjoel.com/mail/accounts`, sign in with the access key, give the account a label, and choose Connect Gmail or Connect Outlook. Repeat for each account.

Claude Code:

```bash
claude mcp add --transport http mail https://mcp.hjoel.com/mail
```

claude.ai: Settings, Connectors, Add custom connector, URL `https://mcp.hjoel.com/mail`.

Either opens a browser for the access key. A tenant with no connected account is taken to the accounts page first.

## Checking

```bash
curl -si https://mcp.hjoel.com/mail -X POST | grep -i -e '^HTTP' -e www-authenticate   # 401 with resource_metadata
curl -s https://mcp.hjoel.com/.well-known/oauth-authorization-server/mail | head -c 200
kubectl -n mail-mcp logs deploy/mail-mcp | head                                        # lists the enabled providers and redirect URIs
curl -s https://mcp.hjoel.com/healthz                                                  # xpm-mcp, untouched
```
