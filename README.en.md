# Anotify

[中文](README.md) | **[English](README.en.md)**

Anotify is a self-hosted work orchestrator. External events enter through a **source**. The hub turns the chain you installed into tasks and dispatches them to your own machines (**nodes**), which run **capabilities**. When a capability script finishes, `anode emit` hands the result to the next hop. The console keeps the whole run: which event, which tasks, and the logs on the node.

The hub is one Go binary and one SQLite file. It receives, dispatches, and records. It does not run your scripts in its own process.

## What a chain looks like

```
source (webhook / cron / manual)
        │  event
        ▼
     hub anotify
        │  tasks from the source's targets and each capability's next
        ▼
   node anode ── runs this hop's script
        │
        ├─ no emit ──► the chain stops here
        └─ anode emit --to <next> ──► the hub dispatches the next hop
```

Four objects show up everywhere:

| Object | What it is |
| --- | --- |
| **Namespace** | The isolation boundary. Capabilities, sources, and tasks belong to one namespace. |
| **Capability** | One hop: parameters, the script to run, and who may receive the result (`next`). |
| **Source** | Where events come in. Webhook, cron, or manual, plus which capabilities to target. |
| **Node** | The machine that runs scripts. Register it in the console, then install `anode` with the token. |

A **playbook** packages a chain: capabilities, a source, and the values you fill in at install time. One install is one runnable instance. Install the same package again with different values and the instances stay independent. Ready-to-install packages live in [`examples/playbooks/`](examples/playbooks/).

| Example | What it does |
| --- | --- |
| [`issue-fix`](examples/playbooks/issue-fix/README.md) | Give it an issue number. It decides whether the issue is real, then changes the repo, opens a PR, and reviews it. |
| [`issue-solve`](examples/playbooks/issue-solve/README.md) | Decides whether to act, and turns actionable work into a ticket for an executor. |
| [`pr-triage-notify`](examples/playbooks/pr-triage-notify/README.md) | A webhook arrives, the change size is judged, high-risk changes alert, the rest are recorded. |

## Up and running in 3 minutes

Docker is enough. If the image pulls, you do not need to clone, and you do not need Go or Node.

```bash
docker run -d --name anotify -p 8080:8080 -v anotify-data:/data \
  ghcr.io/zzjcool/anotify:latest
```

If the pull returns `unauthorized`, the GHCR package is not public yet. Clone once and build inside the container (the host still needs no Go or Node):

```bash
git clone --depth 1 https://github.com/zzjcool/anotify.git && cd anotify
docker build -t anotify .
docker run -d --name anotify -p 8080:8080 -v anotify-data:/data anotify
```

Open <http://localhost:8080>:

1. Register the first account. **That user becomes the administrator.** Passkey, or username and password.
2. The home page checklist is "first event": **create a source → create a capability → register a node.** To run a chain that already exists, install a package from [`examples/playbooks/`](examples/playbooks/) on the Playbook page.
3. On the Sources page, choose "Fire now" to emit one event with that source's configured payload.

Inside the container `ANOTIFY_RP_ID` defaults to `localhost`, and Passkeys work only for `localhost`. For a phone or for other people, do the next section first.

Stop the container with `docker stop anotify && docker rm anotify`. Data stays in the `anotify-data` volume. `docker volume rm anotify-data` deletes it.

## Deploying on a public host

Passkeys are bound to a domain. `ANOTIFY_RP_ID` must equal the domain you use to open the hub (no scheme, no port). `ANOTIFY_RP_ORIGIN` includes the scheme. Change them together, or registration and login both fail.

docker compose, once the env file is filled in:

```bash
cp .env.compose.example .env   # set ANOTIFY_RP_ID / ANOTIFY_RP_ORIGIN to your domain
make up                        # docker compose up -d, image from GHCR
make down                      # stop and remove the container; the SQLite volume stays
```

`notify.example.com` in `.env.compose.example` is a placeholder. Copying it unchanged still passes compose's non-empty check, and the hub then serves that placeholder domain, so every Passkey fails. Set both values to your domain first.

Behind a reverse proxy or CDN:

- Do not rewrite or drop the headers the hub sets: `Content-Security-Policy`, `X-Frame-Options`, `X-Content-Type-Options`, `Referrer-Policy`, `Permissions-Policy`. An HTTPS deployment also sends `Strict-Transport-Security`. A second copy on nginx or the CDN drifts away from the hub's copy.
- `ANOTIFY_RP_ORIGIN` must be the public URL people actually open. TLS ends at the proxy, so the process never sees `r.TLS`. This variable decides whether the session cookie is `Secure` and whether HSTS is sent. The cookie is `Secure` only when the value is an explicit `https://…`. An `http://` value logs `server.cookie.insecure` at startup.

With your own reverse proxy or tunnel:

```bash
docker run -d --name anotify -p 8080:8080 -v anotify-data:/data \
  -e ANOTIFY_RP_ID=notify.example.com \
  -e ANOTIFY_RP_ORIGIN=https://notify.example.com \
  ghcr.io/zzjcool/anotify:latest
```

The image is `ghcr.io/zzjcool/anotify`. Pushes to `main` build `latest` and `sha-<short-hash>`. A `v*` tag adds a version tag (`.github/workflows/docker.yml`). If the pull is denied, set the compose `image:` to `build: .`, or run `make docker` locally.

## Sending events in

Two entrances, one receipt shape.

**Webhook.** The URL issued with the source carries the token. The token is the credential. The request itself is not logged in:

```bash
curl -X POST https://your-domain/v1/hooks/<token> \
  -H "Content-Type: application/json" \
  -d '{"payload":{"issue":649}}'
```

**API key.** On the API Keys page, create a key with scope `notify:send` (prefix `ant_send_`; the plaintext is shown once):

```bash
curl -X POST https://your-domain/v1/namespaces/{namespace}/events \
  -H "Authorization: Bearer ant_send_..." \
  -H "Content-Type: application/json" \
  -d '{"source":"github","type":"pull_request.opened","id":"pr-1234-opened","payload":{"pr":1234,"repo":"acme/api"}}'
```

- `source` is the source's name in the namespace. If `type` is omitted, the source name is used.
- `id` is the idempotency key for this delivery. Within one source and the retention window, the same `id` is accepted once (the receipt says `duplicate: true` and nothing new is dispatched). The same `id` outside the window is a new event. Dedup is namespace + source + `id`, not across sources.
- `payload` is any JSON object. It overlays the source's base payload. It is not a deep merge.

Fields and error codes are defined in [`api/ingress.yaml`](api/ingress.yaml). `/docs.html` in the console is the generated reading view of the same contract.

## Nodes

`anode` is what actually runs a capability. After you register a node in the console, the page shows this command (the token plaintext is shown once):

```bash
curl -fsSL https://<hub-domain>/install-anode.sh | sh -s -- \
  --name node-a --server https://<hub-domain> --token <node-token>
```

`--token` lands in shell history. For a long-lived install, use a mode-0600 file instead: `--token-file /root/anode.token`. Pass only one of the two.

The script downloads the binary, checks sha256, preflights the token with `anode serve --check`, then `anode install` writes the files and installs a systemd service. Do not put `sudo` on the command; the script raises itself from the terminal. When it finishes, the node should show online in the console.

- Upgrade: run the same command again (keep the existing `anode.yaml`, replace the binary, restart).
- Uninstall: `sh install-anode.sh --uninstall` (config is removed by default; `--keep-config` keeps it; `--purge` also removes the data directory).
- Download order, service mode, and how to read a failed preflight: [`docs/anode-install.md`](docs/anode-install.md).

To manage the binary yourself:

```bash
make anode
./anode install --name node-a --server wss://<hub-domain> --token-file /root/anode.token
./anode serve --config /etc/anode/anode.yaml --data /var/lib/anode
```

`anode install` only writes files. It does not register the node, issue a token, or call `systemctl`. The token is issued after the hub registers the node. Flags for the three subcommands are in [`docs/anode-cli.md`](docs/anode-cli.md).

Inside a capability script, hand this hop's result to the next one. Zero emits means the chain stops here, and that is a valid result:

```bash
anode emit --to <next-capability> --data '{"ok":true}'
```

## Developing

Architecture, tests, and decisions that already burned someone are in [`DEVELOPMENT.md`](DEVELOPMENT.md). Where to start reading docs is [`docs/README.md`](docs/README.md).

```bash
cp .env.example .env.local
make dev-local    # hub on this machine only, http://localhost:8080
make dev          # also start cloudflared from .env.local
make pr-ready     # the gate before push: make ci, then the e2e suites this diff selects
```

The two Passkey values in `.env.local` must match the address you open. `ANOTIFY_RP_ID=localhost` works only at <http://localhost:8080>.

## Environment

Every variable, its default and what it does live in **one** table: [README.md 环境变量](README.md). This page deliberately keeps no copy — a new knob has exactly one place to land, and the table is rendered from `scripts/check-env-docs.mjs` (`make env-docs`).

The ones you are most likely to touch, with their defaults:

| Variable | Default | What it decides |
| --- | --- | --- |
| `ANOTIFY_ADDR` | `:8080` | Where the hub listens inside the container. This is **not** the host port. |
| `ANOTIFY_HOST_PORT` | `8080` | Host-side port mapping in `docker-compose.yml` only; the server never reads it. |
| `ANOTIFY_RP_ID` | `localhost` | WebAuthn RP domain (no scheme, no port). Must equal the domain people open. |
| `ANOTIFY_RP_ORIGIN` | `http://localhost:8080` | WebAuthn origin (with scheme). Passkey registration fails when it does not match the real address. |
| `ANOTIFY_REGISTRATION` | `first-user-only` | Who may sign up: first user on an empty database, `open` (public hosts: don't), or `invite` (rejected at startup, not implemented). |

The two that bite on a public host are `ANOTIFY_RP_ID` / `ANOTIFY_RP_ORIGIN`: they must equal the address people actually open.

On upgrade, the default changed from open registration to `first-user-only`. An instance that already has users closes registration as soon as it comes up on this default. Set `ANOTIFY_REGISTRATION=open` to keep the old behavior.

On upgrade, an `.env` that set `ANOTIFY_PORT` must be renamed to `ANOTIFY_HOST_PORT` (same value). The old name only fed the compose host-port mapping; leaving it in place falls back to 8080, so the instance moves port — which can collide, or stop matching `ANOTIFY_RP_ORIGIN`.

## Security

- API keys are stored as argon2id hashes. The plaintext appears once, at creation. The scope in use is `notify:send`, which guards `POST /v1/namespaces/{namespace}/events`.
- Sign-in is a Passkey or a password. The session is an httpOnly cookie. Every account keeps at least one method: set a password before deleting the last Passkey, and have a Passkey before removing the password.
- Self-service registration defaults to the first user on an empty database (`ANOTIFY_REGISTRATION=first-user-only`). Being signed in is the gate for almost every write, including deploying a capability, firing a run, and issuing a node token. Confirm the default before exposing the instance on the public internet.
- `*.db`, `.env.local`, and `.env.dev` stay out of git.

License: MIT.
