# Anotify · Get notified when your agents finish

[中文](README.md) | **[English](README.en.md)**

When an Agent finishes a task it reports one event; the hub runs the chain you
defined on your nodes (analysis, evidence capture, alert scripts, …) and the whole
run stays inspectable in the console: event → task chain → logs.
Passkey passwordless login (or an optional password), single binary — easy to self-host.

> This repository evolved from a prototype into a full implementation.
> **The Web Push delivery domain has been retired entirely** (decision V4-D7, see
> [`docs/contracts/v4/CONTRACT.md`](docs/contracts/v4/CONTRACT.md)) — we no longer push
> notifications to phones; "notification" now means the event stream and task chain,
> and where it goes is decided by your own capability scripts. The only authority for
> behaviour is **code + tests + `docs/contracts/`**; start at [`docs/README.md`](docs/README.md).

## 🚀 Up and running in 3 minutes

Docker is all you need: no Go, no Node, no cloudflared — and no clone either, as long as the image pulls.

```bash
docker run -d --name anotify -p 8080:8080 -v anotify-data:/data \
  ghcr.io/zzjcool/anotify:latest
```

> If the pull fails with `unauthorized` (the GHCR package is not public yet), build the same image
> locally instead — that needs one clone, but the build runs entirely inside containers, so your
> machine still needs no Go / Node:
>
> ```bash
> git clone --depth 1 https://github.com/zzjcool/anotify.git && cd anotify
> docker build -t anotify .
> docker run -d --name anotify -p 8080:8080 -v anotify-data:/data anotify
> ```

Open <http://localhost:8080>:

1. Create the first account (**the first user becomes admin automatically**) — Passkey or
   username + password, either works
2. Follow the three-step "first event" checklist on the home page: **create a source → create a
   capability → register a node** (see "Node (anode)" below)
3. To see data immediately, hit “Fire now” on the Sources page (emits an event with the source's
   configured payload); to have an external agent report, use the curl under "Connect your agent"

> This is a local trial setup: `ANOTIFY_RP_ID` defaults to `localhost` inside the container, and
> Passkeys only work on `localhost`. To reach the hub from a phone or from other people, read the
> next section first.
> Stop and clean up: `docker stop anotify && docker rm anotify`; the data stays in the
> `anotify-data` volume (`docker volume rm anotify-data` deletes it).

## 🌐 Deploying to the internet (Passkeys need an HTTPS domain)

Passkeys (WebAuthn) are bound to a domain: `ANOTIFY_RP_ID` must **equal the domain you use to
reach the hub** (no scheme, no port), and `ANOTIFY_RP_ORIGIN` includes the scheme. Change one and
you must change the other, otherwise registration and login both fail.

Option 1: docker compose (recommended — one command once it is configured):

```bash
cp .env.compose.example .env   # point ANOTIFY_RP_ID / ANOTIFY_RP_ORIGIN at your own domain
make up                        # = docker compose up -d (pulls the official image from GHCR)
make down                      # stop and remove the container (the SQLite volume survives)
```

`notify.example.com` in `.env.compose.example` is a **placeholder**: `cp` it as-is and compose's
required-variable check passes (the variables are non-empty) — but the hub then serves the
placeholder domain and every Passkey registration/login fails. Change both values to your own
domain first.

Option 2: plain `docker run`, with your own reverse proxy / tunnel in front:

```bash
docker run -d --name anotify -p 8080:8080 -v anotify-data:/data \
  -e ANOTIFY_RP_ID=notify.example.com \
  -e ANOTIFY_RP_ORIGIN=https://notify.example.com \
  ghcr.io/zzjcool/anotify:latest
```

The image lives on GHCR: `ghcr.io/zzjcool/anotify`. Pushing to main builds `latest` +
`sha-<short-hash>`; a `v*` tag adds a version tag (CI in `.github/workflows/docker.yml`). If the pull
is restricted, switch the compose `image:` to `build: .` and build in place (`make docker` is the
local entry point for building an `anotify` image).

## 📮 Connect your agent

Create a source in the console (the event entrance: scheduled / webhook / manual), then create an
API key with `notify:send` on the API Keys page (prefix `ant_send_`, plaintext shown once), and POST
events to the hub:

```bash
curl -X POST https://your-domain/v1/namespaces/{namespace}/events \
  -H "Authorization: Bearer ant_send_..." \
  -H "Content-Type: application/json" \
  -d '{"source":"github","type":"pull_request.opened","id":"pr-1234-opened","payload":{"pr":1234,"repo":"acme/api"}}'
```

- `source` is required and is the **source name** inside the namespace (not an id, not a token);
  `type` falls back to the source name when omitted
- `id` is the external delivery idempotency key: within one source, the same `id` inside the
  retention window counts as one event (the dedup key is namespace + the source's stable id + `id`, so
  different sources never dedup each other; receipt says `duplicate: true`, no second dispatch); outside the
  window it is a new event
- `payload` is any JSON object (it overrides the source's base payload one level deep, no deep merge)
- API keys are stored as argon2id hashes only, with a scope set that currently holds only
  `notify:send` (it guards exactly this endpoint)

The console home page's "Connect your agent" block gives the pi plugin install command —
`pi install npm:pi-anotify`; the `/docs.html` page carries the same copy-pasteable snippet, and the
authoritative field list and error codes are in `api/ingress.yaml`.

## 🖥 Node (anode)

The hub only dispatches — **the node is what actually executes capabilities**. `anode` is a
separate binary you run on your own machine: it connects to the hub, pulls capabilities,
runs them, and reports results/emits. The default path is **one command** — the line the
hub's Nodes page hands you after you register a node (it uses `--token`, and the plaintext token
is shown only once):

```bash
curl -fsSL https://<hub-domain>/install-anode.sh | sh -s -- \
  --name node-a --server https://<hub-domain> --token <node-token>
```

`--token` stays in your shell history, so prefer a 0600 file for day-to-day use:
`--token-file /root/anode.token` (only one of the two; upgrades and token rotation work the same).

It downloads the binary and verifies its sha256, pre-flights the token with
`anode serve --check`, stages files with `anode install`, installs a systemd service
(`system` / `user` / `none`), polls until it is `active`, then prints a summary. Afterwards the
node should show as online on the hub's Nodes page. **Do not add `sudo` to the command** —
the script escalates by itself through your terminal.

- upgrade = **re-run the same command** (keeps the existing `anode.yaml`, swaps the binary, restarts)
- uninstall = `sh install-anode.sh --uninstall` (removes the config too; `--keep-config` keeps it, `--purge` also deletes the data dir)
- full walkthrough (download priority, service modes and privilege escalation, pre-flight diagnostics, security) lives in `docs/anode-install.md`

Without the script (you drive the binary, unit and service yourself):

```bash
make anode                                  # build ./anode (with version metadata)
./anode install --name node-a --server wss://<hub-domain> --token-file /root/anode.token
./anode serve --config /etc/anode/anode.yaml --data /var/lib/anode
./anode --version                           # {"version":"<version>+<commit>","commit":"<sha>"}

make docker-anode                           # node image (a container is a node)
```

The token is issued after registering the node in the hub
(`POST /v1/nodes` → `POST /v1/nodes/{name}/tokens`, plaintext returned once).
`anode install` only writes files (no `sudo`, no `systemctl`); see `docs/anode-cli.md` for the
full CLI (three subcommands and their flags).

## 🧑‍💻 Contributing

> Every domain below is an **example**: `<your-domain>` is a placeholder and `dev.openaaas.org` is
> the maintainer's dev domain — replace both with your own. If you only work locally, `localhost`
> is enough everywhere.

### First-time setup (once per machine)

```bash
# 1. Install deps (Go ≥1.25, Node 22, cloudflared, Chrome)
brew install go node@22 cloudflared

# 2. Clone (HTTPS — no GitHub SSH key needed)
git clone https://github.com/zzjcool/anotify.git && cd anotify

# 3. Configure local env (.env.local is gitignored, holds secrets)
cp .env.example .env.local
# The template points at localhost; for your own domain change ANOTIFY_RP_ID / ANOTIFY_RP_ORIGIN
```

Key fields in `.env.local` (template default = localhost):

```
ANOTIFY_ADDR=:8080
ANOTIFY_STATIC=./web
ANOTIFY_RP_ID=localhost                   # the domain you use to reach the hub (no scheme/port)
ANOTIFY_RP_ORIGIN=http://localhost:8080   # https://<the domain you use to reach the hub>
```

The Passkey RP must equal the access domain: `ANOTIFY_RP_ID=localhost` is only valid on
<http://localhost:8080>.

### Daily start

```bash
make dev          # server + cloudflared quick tunnel (random trycloudflare domain); Ctrl-C stops both
make dev-local    # local server only, no tunnel
```

`make dev` reads `.env.local` → ensures `web/*.html` → checks the port → starts the tunnel in the
background → runs `go run ./cmd/server` in the foreground (using the `web/` sources, so frontend
changes are live). It uses a **quick tunnel** by default (a random domain that changes on every
start, so Passkeys are not usable then — the script seeds an auto-login page instead). For a stable
domain use a named tunnel, below.

After start:

- **Local**: <http://localhost:8080>
- Homepage redirects to login → create the first account (first user becomes admin)
- Prefer a password? Pick password sign-up on the form, or set one later under **Security & login**
  (Passkey and password coexist)
- server log: `tail -f /tmp/anotify-dev.log`; tunnel log: `tail -f /tmp/anotify-tunnel.log`

| Command | Purpose |
| --- | --- |
| `make dev` | dev: server + quick tunnel (random domain) |
| `make dev-local` | dev: local server only, no tunnel |
| `make build` | build both product binaries: `anotify` (embeds fingerprinted frontend) + `anode` (node) |
| `make test` | Go unit tests |
| `make ci` | PR fast gate: contract / ratchets / lint / unit tests (no e2e) |
| `make pr-ready` | gate before push: `make ci` plus the e2e suites this change selects (same as the GitHub PR) |
| `make e2e` | full end-to-end tests (~57s, 968 assertions) |
| `make e2e-one S=auth_flow` | run a single suite |

### Cloudflare named tunnel (a fixed domain as RP_ID)

A fixed domain (instead of a random trycloudflare URL) as WebAuthn RP_ID makes Passkeys reusable.

```bash
cloudflared tunnel login                       # browser auth (creates ~/.cloudflared/cert.pem)
cloudflared tunnel create anotify              # note the returned UUID
```

Create `~/.cloudflared/config.yml` (replace `<UUID>` and `<your-domain>`):

```yaml
tunnel: <UUID>
credentials-file: /Users/<you>/.cloudflared/<UUID>.json

ingress:
  - hostname: <your-domain>
    service: http://localhost:8080
  - service: http_status:404
```

Bind DNS, point `.env.local`'s RP at that domain, then start the named tunnel:

```bash
cloudflared tunnel route dns anotify <your-domain>

ANOTIFY_TUNNEL=named ANOTIFY_TUNNEL_NAME=anotify make dev   # named tunnel instead of the quick one
```

`ANOTIFY_TUNNEL=named` makes `scripts/dev.sh` run `cloudflared tunnel run anotify` (using the
`config.yml` above) and print `ANOTIFY_RP_ORIGIN` as the access URL (it falls back to
`https://dev.openaaas.org` when that variable is unset, so set it explicitly for a named tunnel).
Temporary tunnels
(`cloudflared tunnel --url`) are for one-off real-device testing only: the URL changes each time and
invalidates every Passkey.

### Testing

```bash
make ci                  # PR fast gate: contract + ratchets + lint + embed frontend + unit tests
make pr-ready            # gate before push: the line above plus the selected e2e suites
make test                # Go unit tests (independent of e2e; default build does not embed dist)
make e2e                 # full end-to-end tests (~57s, parallel, 968 assertions)
make e2e-one S=auth_flow # run a single suite
make fe-clean            # wipe web/*.html and internal/server/dist (next make fe rebuilds from scratch)
make integration         # integration tests (health / cache tiers / auth matrix)
node scripts/ws_test.mjs # WS receiver (needs SEND_KEY)
go run ./cmd/devseed     # seed test user + keys + sessions
```

> See `E2E_TESTING.md` for the e2e suite system (17 suites, parallel runner, structured JSON results).

#### After deleting / renaming a page

`web/` and `internal/server/dist/` are gitignored build outputs, but **you cannot clean them by
hand** any more:

- `make fe` prunes `web/*.html` and anything in `dist/` that "this round did not produce", printing
  every deletion;
- `make check-dist-fresh` names any leftover in `dist/` whose source no longer exists and fails
  (it does not silently delete);
- for a full reset use `make fe-clean`, then `make fe`.

### Architecture

`source` must be the name of an **existing** source: create a Manual source first
(the example uses `agent`, as in step 1 of `docs.html#agent`), otherwise the request
below returns `404 source not found` when copied.

```bash
curl -X POST https://your-domain/v1/namespaces/{namespace}/events \
  -H "Authorization: Bearer ant_live_..." \
  -H "Content-Type: application/json" \
  -d '{"source":"agent","type":"agent_done","id":"delivery-1","payload":{"repo":"acme/api"}}'
```

- **Two products**: hub `anotify` (`cmd/server`: resource API + dispatch, **never executes
  capabilities**) and node `anode` (`cmd/anode`: `serve` / `install` / `emit`, the machine that
  actually runs them)
- **Single binary**: Go + `go:embed` bundles frontend + SQLite (pure Go, no CGO)
- **The hub never executes**: execution lives only on nodes (mechanically checked: no `os/exec`
  in central packages)
- **Path separation**: `/v1/*` dynamic API (no-store), static assets via CDN cache
  tiering (hash-fingerprinted files are immutable)

> v4 behaviour and API follow the code and the five specs under `api/`; the v3 `cmd/agent` is retired
> together with the Broker abstraction (no compatibility layer).

| Variable | Default | Description |
| --- | --- | --- |
| `ANOTIFY_ADDR` | `:8080` | Listen address |
| `ANOTIFY_DB` | `./anotify.db` | SQLite path |
| `ANOTIFY_STATIC` | empty (embed) | Local static directory (dev: `./web`) |
| `ANOTIFY_RP_ID` | `localhost` | WebAuthn RP domain (= access domain) |
| `ANOTIFY_RP_ORIGIN` | `http://localhost:8080` | WebAuthn Origin (with protocol). **Only an explicit `https://…` gets a `Secure` session cookie**; behind a TLS-terminating proxy write `https://…` here, otherwise the cookie has no `Secure` (startup logs a `server.cookie.insecure` WARN) |
| `ANOTIFY_CDN_PREFIX` | empty | CDN prefix (production static acceleration) |
| `ANOTIFY_REGISTRATION` | `first-user-only` | Self-service sign-up policy (#574): `first-user-only` = only the first user of an empty database may register (afterwards `403 registration_closed`); `open` = anyone can register (logs a WARN, **do not use on public deployments**). `invite` is not implemented yet and refuses to start |

> Upgrade note: the default changed from open sign-up to `first-user-only`, so **an existing deployment
> closes self-service sign-up as soon as it upgrades**. To keep the old behaviour: `ANOTIFY_REGISTRATION=open`.
> The effective state is exposed at `GET /v1/auth/registration`.

## File Structure

```
cmd/server/         single binary entrypoint
cmd/devseed/        test seeding tool
internal/
  store/            SQLite data access + schema
  auth/             Passkey(WebAuthn)/password sign-up + password(argon2id) + API Key(argon2id) + sessions
  api/              event ingress + resource routes (see api/*.yaml)
  ws/               node long-poll connections + dispatch
  route/            event → task routing and pruning (shared pure logic)
  protocol/         hub ↔ node wire protocol
  playbook/         playbook parse / render / install
  yamldoc/          YAML document layer (single-document rule)
  server/           route assembly + static assets(CDN cache tiers) + embed
web/                frontend (static HTML + Tailwind CDN + tokens.css)
scripts/hash.mjs    fingerprint script (content-hash + reference rewrite + manifest)
scripts/integration.sh / ws_test.mjs                  test scripts
```

### Doc map

| Doc | Audience | Content |
| --- | --- | --- |
| **[DEVELOPMENT.md](DEVELOPMENT.md)** | Developers / Agents | Architecture decisions, dev workflow, test system, gotchas (must-read) |
| **[AGENTS.md](AGENTS.md)** | Sub-agents | Conventions, specs, pitfalls |
| **[docs/README.md](docs/README.md)** | Everyone | Doc index: what is authoritative, what is a snapshot, how to change behaviour |
| **[E2E_TESTING.md](E2E_TESTING.md)** | Developers | End-to-end test system (`make e2e` gate) |
| **[examples/playbooks/](examples/playbooks/)** | Users | Installable playbook examples (event → verdict → alert/audit), with empty-environment steps |

## API (/v1)

> The authoritative v4 definition is the five specs under `api/` (agent / auth / events /
> ingress / resource); the docs page is generated by `make sitegen` (visit `/docs.html`).
> The table below lists v3 flat endpoints, some retired by the v4 resource API
> (`/v1/notify`, `/v1/stream`, `/v1/notifications`) — kept for historical reference only.

| Endpoint | Description |
| --- | --- |
| `POST /v1/auth/register[/options]` | Passkey registration |
| `POST /v1/auth/password/register` | Password sign-up (username + password) |
| `POST /v1/auth/login[/options]` | Passkey login |
| `POST /v1/auth/password/login` | Password login (username + password) |
| `GET/POST/DELETE /v1/auth/password` | Password status / set / change / remove (session required) |
| `POST /v1/notify` | **Deleted** — v4 uses `POST /v1/namespaces/{namespace}/events` (Bearer Key, scope=notify:send) |
| `GET /v1/stream` | **Deleted** — v4 long-lived connections are the node stream in `api/agent.yaml`; the console reads events via `GET /v1/console/events` |
| `GET/POST /v1/keys` | API Key management |
| `GET /v1/notifications` | **Deleted** — in v4 the event stream *is* the notification history: `GET /v1/console/events` |

> v3's `/v1/notify` (`title` / `agentState` / `deviceTags` payload) is **deleted**: calling it returns 404,
> not "the old behaviour". Same for every flat endpoint marked *Deleted* in the table above;
> the v3 tag/level delivery rules are kept as history only.

## Environment Variables

| Variable | Default | Description |
| --- | --- | --- |
| `ANOTIFY_ADDR` | `:8080` | Listen address |
| `ANOTIFY_DB` | `./anotify.db` | SQLite path |
| `ANOTIFY_STATIC` | empty (embed) | Local static directory (dev: `./web`) |
| `ANOTIFY_RP_ID` | `localhost` | WebAuthn RP domain (= access domain) |
| `ANOTIFY_RP_ORIGIN` | `http://localhost:8080` | WebAuthn Origin (with protocol) |
| `ANOTIFY_CDN_PREFIX` | empty | CDN prefix (production static acceleration) |

## Security

- API Keys are stored as **argon2id hashes only**; plaintext shown once at creation,
  with a scope set that currently holds only `notify:send` (it guards the event ingress
  `POST /v1/namespaces/{ns}/events`)
- Passkey (WebAuthn) passwordless; an optional password can be set at sign-up or later under
  Security & login. Sessions via httpOnly cookies
- **Every account keeps at least one login method**: deleting the last Passkey requires a password,
  removing the password requires a Passkey
- `*.db` / `.env.local` / `.env.dev` are gitignored — do not commit
