# Configuration Guide

Everything is configured through environment variables. There is no config file.

## Core Settings

| Variable | Default | Description |
|---|---|---|
| `LANTERN_PORT` | `7654` | The port the HTTP server binds to. |
| `LANTERN_DB_PATH` | `/data/lantern.db` | Absolute or relative path to the SQLite DB file. |
| `LANTERN_RETENTION_DAYS` | `30` | Days of status history to keep. Must be at least 1. `0` would delete every row on the next hourly sweep, so `0` and negatives are refused with a log line and the default is used instead. |

## Automation & Health

| Variable | Default | Description |
|---|---|---|
| `LANTERN_STALE_HOURS` | `24` | If a service does not send a heartbeat within this window, Lantern marks it as `stale` (Down). |

## Native Docker Discovery

Lantern polls the Docker daemon and records a heartbeat for every container it finds.
Containers register themselves the first time they are seen. Nothing to configure per
service.

There are two ways to reach the daemon:

- **Unix socket** (default): mount `/var/run/docker.sock` into the container.
- **TCP / socket proxy** (recommended): set `DOCKER_HOST` to point at a proxy such as
  [`docker-socket-proxy`](https://github.com/Tecnativa/docker-socket-proxy). No socket
  mount needed, and the proxy grants only the API surface Lantern uses.

| Variable | Default | Description |
|---|---|---|
| `LANTERN_DOCKER_DISCOVERY` | `true` | Enables the container poller. Disabled only by the literal value `false`, so a typo leaves discovery working rather than silently off. |
| `LANTERN_DOCKER_POLL_SECONDS` | `60` | How often to poll the Docker daemon. Floored at `10` so a mistake cannot hammer the socket. |

The standard Docker environment variables decide how the daemon is reached:

| Variable | Default | Description |
|---|---|---|
| `DOCKER_HOST` | *(unset, uses `/var/run/docker.sock`)* | Docker endpoint URL. Supports `unix://`, `tcp://`, `http://`, and `https://` schemes. |
| `DOCKER_TLS_VERIFY` | `0` | Set to `1` to enable mutual TLS. Requires `DOCKER_CERT_PATH`. |
| `DOCKER_CERT_PATH` | `~/.docker` | Directory containing `ca.pem`, `cert.pem`, and `key.pem` for TLS connections. |

Mount the socket to enable it (classic path):

```yaml
volumes:
  - /var/run/docker.sock:/var/run/docker.sock:ro
```

If the socket is missing or unreachable, Lantern logs one line at startup and discovery
stays inactive. It doesn't retry or error on every tick. Pushed heartbeats and active
monitors carry on regardless.

> **Security note**: `:ro` applies to the *mount point*, not to the Docker API. The
> daemon still accepts writes over that socket, so anything that can reach it can start,
> stop and create containers. Treat socket access as root on the host, and keep Lantern's
> admin routes authenticated.

### Socket Proxy

Mounting the raw Docker socket gives Lantern, and anything else that can reach it,
unrestricted daemon access. That is root on the host. A socket proxy such as
[`docker-socket-proxy`](https://github.com/Tecnativa/docker-socket-proxy) exposes only the
endpoints Lantern needs. Point `DOCKER_HOST` at the proxy over TCP:

```yaml
services:
  socket-proxy:
    image: tecnativa/docker-socket-proxy
    container_name: socket-proxy
    restart: unless-stopped
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock:ro
    environment:
      CONTAINERS: 1   # list containers + inspect (discovery, metadata, logs)
      INFO: 1         # GET /info, used by the TCP availability probe
      POST: 1         # POST /containers/{id}/restart, for the restart action
    networks:
      - socket-proxy

  lantern:
    image: ghcr.io/manasvinyadav/lantern:v0.72.0
    container_name: lantern
    restart: unless-stopped
    ports:
      - "7654:7654"
    volumes:
      - lantern_data:/data
      # No socket mount. Lantern connects over DOCKER_HOST instead.
    environment:
      - DOCKER_HOST=tcp://socket-proxy:2375
      - LANTERN_AUTH_TOKEN=${LANTERN_AUTH_TOKEN:-}
    networks:
      - socket-proxy
    depends_on:
      - socket-proxy

volumes:
  lantern_data:

networks:
  socket-proxy:
```

`DOCKER_HOST` is parsed at startup and reported in the log:

```
docker: transport = TCP (http://socket-proxy:2375)
```

For a Unix socket the log reads:

```
docker: transport = Unix socket (/var/run/docker.sock)
```

### Opting a container out

Add a label to any container that should not appear on the dashboard:

```yaml
labels:
  lantern.ignore: "true"
```

The value is compared case-insensitively and surrounding whitespace is ignored.

### Status mapping

One `GET /containers/json` call covers every container, so discovery costs one request
per interval regardless of how many containers the host runs. Each container's Docker
state and healthcheck are mapped as follows:

| Docker state | Healthcheck | Lantern status |
|---|---|---|
| `running` | `healthy`, or no healthcheck declared | `up` |
| `running` | `health: starting` | `degraded` |
| `running` | `unhealthy` | `degraded` |
| `restarting`, `paused` | — | `degraded` |
| `exited`, `dead`, `created`, `removing` | — | `down` |
| anything else | — | `unknown` |

A running container whose healthcheck hasn't passed yet reports `degraded` rather than
`up`, so something still booting never shows a green card. A container that declares no
healthcheck is taken at its word.

The Docker status line is carried through verbatim as the beat message, so cards read
`Up 4 days (healthy)` or `Exited (0) 4 hours ago`.

### Monitoring things Docker cannot see

Lantern runs in a container, so the host's systemd units, remote machines and cron jobs
are invisible to it. Push those with `POST /api/status`, optionally with a measured
`latency_ms`, or set up an active HTTP/TCP/ping monitor.

## Security / Authentication

To secure the write and administrative endpoints, set one of the following:

| Variable | Description |
|---|---|
| `LANTERN_AUTH_TOKEN` | Installation-wide bearer token, sent as `Authorization: Bearer <TOKEN>`. The right credential for scripts that push status. Authenticates as **admin**, never owner. See [Users & roles](#users--roles). |
| `LANTERN_AUTH_USER` | Username for the first account. Seeds the store on first boot; also accepted as HTTP Basic Auth. |
| `LANTERN_AUTH_PASS` | Password for it. **Required whenever `LANTERN_AUTH_USER` is set.** Lantern refuses to start with a username and no password: an empty stored password compares equal to an empty submitted one, which would let any caller in as owner. |

### Users & roles

Every account has one of three roles:

| | viewer | admin | owner |
|---|---|---|---|
| Read the dashboard, history, incidents, badges | ✅ | ✅ | ✅ |
| Push status, trigger checks, toggle maintenance | | ✅ | ✅ |
| Services, monitors, groups, alert routes, branding, quiet hours, announcements | | ✅ | ✅ |
| Backup, webhook URLs, config export/import, audit log | | ✅ | ✅ |
| Create, disable, re-role and remove accounts | | | ✅ |

Roles are coarse. Per-service access for a *person* isn't something Lantern needs, and
per-service access for a *machine* already exists as
[scoped API tokens](#scoped-api-tokens-at-rest), which are a separate axis that roles
don't touch.

A **viewer** is read-only, and is also refused on the routes carrying installation-wide
secrets. `GET /api/backup` would hand them every password hash, `GET /api/webhooks` every
webhook URL, `GET /api/config/export` the whole configuration, and
`GET /api/admin/audit-log` everything anyone has done. All `403`.

The gate lives in the auth middleware and runs before any handler. The dashboard also
hides controls a role can't use, but that's cosmetic; an API call that skips the UI is
refused just the same. Roles are read from the database on every request rather than
stamped onto the session, so **demoting or disabling someone takes effect on their very
next request** rather than at their next sign-in.

Two things Lantern won't let you do, since both strand the install with no way back short
of editing the database by hand:

- delete, disable, or demote the **last enabled owner** (`409`)
- delete the account **you are signed in as** (`409`)

Manage accounts at **Settings → Users**, which only an owner sees, or through
[`/api/admin/users`](API.md). Account management is refused outright on an install with no
credentials at all. Such an install is wide open, so without that guard anyone who could
reach the port could POST themselves an owner.

**Upgrading from before v0.70:** nothing to do. The single operator in the old
`admin_credentials` row becomes the owner on first boot, password digest carried across
rather than re-hashed, so the same credentials keep working. The legacy table is left
alone so a downgrade still finds what it expects.

### Signing in

Credentials live in the database, not in the environment. Set `LANTERN_AUTH_USER` and
`LANTERN_AUTH_PASS` and Lantern bcrypts them into the `users` table as the owner **on
first boot only**. After that the stored row wins, so a password you change in the
dashboard doesn't get reverted by a stale environment variable on the next restart.

You can skip the environment entirely and set credentials from **Settings → Account &
Security**. That's how you turn sign-in on for a dashboard that's currently open.

Signing in issues an `HttpOnly`, `SameSite=Strict` session cookie. That cookie is also
what authenticates the `/ws` live feed, because a browser's `WebSocket` constructor can't
send an `Authorization` header and header-only auth would leave the dashboard polling.
Failed sign-ins are throttled per client address.

Change **your own** username or password at **Settings → Account & Security**. The current
password is required; a wrong one returns `401`. A successful change revokes your other
sessions and issues a fresh one to the browser that made the change, so your other devices
are signed out and this one isn't. Nobody else's session is touched. New passwords must be
at least 8 characters. An owner resets *someone else's* password from **Settings → Users**,
which also ends that account's sessions.

If `LANTERN_AUTH_TOKEN` is set, turning sign-in on for the first time requires that token.
Setup mode hands an admin session to a caller who has proved nothing, which is only
defensible when the dashboard was already wide open. On a token-configured deployment it
would be a privilege escalation.

### What each mode gates

With **accounts set up**, everything needs a session except the always-open surface below,
and what that session may do depends on its [role](#users--roles).

With **`LANTERN_AUTH_TOKEN` alone**, only writes and admin routes need the token:

- `POST /api/status` and `POST /api/diagnostics`
- `GET`, `PUT` and `POST /api/webhooks`, and `POST /api/webhooks/test`
- `GET /api/backup`
- `PUT /api/auth/credentials`
- `GET` and `PUT /api/branding` and `/api/notifications/schedule`
- every `/api/admin/*` route (the audit log; account management is refused to
  this credential outright)
- every `/api/services/{name}/docker/*` route, including its two `GET`
  endpoints, since they expose container internals and log content
- non-`GET` writes to any `/group`, `/maintenance` or `/monitor` path
- `POST` to any `/check` path
- `DELETE /api/services/{name}`

General dashboard reads stay open and no login wall appears, since there's no password to
type.

> Three of those are `GET` routes, which is easy to miss if you're thinking "reads are
> open". `GET /api/backup` returns the entire database, and `GET /api/webhooks` returns
> webhook URLs in full. A Discord webhook URL or a Telegram bot URL *is* the credential.
> Both were reachable anonymously in this mode before v0.60.0.

With **nothing set**, Lantern is fully open. That's the out-of-the-box state, and it stays
that way so turning the login gate on can't lock an existing deployment out of itself.

Per-service scoped tokens live in the `api_tokens` table. They can push status and use
Docker controls for their own service name only, and get a `403` against any other. They
are also refused on the routes that reach past a single service: the backup, webhook URLs,
config export and import, the audit log, account management, and installation-wide
branding and quiet hours. Both token types keep working under the login gate, so existing
scripts and CI need no changes.

> Before v0.63.1 that second restriction didn't exist. A token issued for one service could
> authenticate against `GET /api/backup` and download a full database snapshot: the
> credential hash, every session hash, every other service's token. If you ran an earlier
> version and have issued scoped tokens, rotate them.

### Always open

Reachable without any credential, regardless of configuration:

- `/status` and the static SPA shell
- `GET /api/public/services`
- `GET /api/public/groups`
- `GET /api/public/services/{name}/uptime`
- `GET /api/public/ws`
- `GET /api/public/banner` and `GET /api/public/branding`
- `GET` and `HEAD /api/badge/{service}.svg`
- `GET /metrics`
- `GET /api/health`
- `GET /api/docs`
- `GET /api/auth/session` and `POST /api/auth/login`

The list is route by route rather than a blanket `/api/public/*` because that prefix is
exempt by pattern: anything registered under it is anonymous automatically, so this list
is the actual boundary. `GET /api/public/services/{name}/metadata` was removed in v0.60.0.
It returned the container image, its IP, its published ports and its host mount paths to
anyone who asked. The gated `GET /api/services/{name}/metadata` still serves that to
authenticated callers.

The shell is served so the login form has somewhere to render. It carries no service data
of its own; that all arrives over the gated `/api` routes, which is also what keeps
`/status` public once you enable sign-in. `/api/health` is what the container
`HEALTHCHECK` polls, so gating it would mark the container unhealthy the moment you turned
auth on. Badges are anonymous so they render in a public README.

### The public live feed

`/ws` and `/api/public/ws` are **separate hubs**. The gated socket carries the full
`status_update` payload plus per-check `heartbeat` deltas. The public one carries a
reduced `status_update` and nothing else: no heartbeat frames, no check history.

Before v0.60.0 both paths were registered to the same hub. `/ws` was gated and
`/api/public/ws` wasn't, so the gate achieved nothing; an anonymous client could open the
public path and get byte-identical broadcasts. Enabling sign-in now actually restricts the
live feed.

### Scoped API tokens at rest

Per-service tokens in `api_tokens` are matched by SHA-256 hash. A row still holding a
plaintext token is upgraded in place the first time that token is used, so the old "insert
a row with `sqlite3`" workflow keeps working while the plaintext drains out of the table.

The upgrade is lazy, and that's the caveat: a token nobody uses again stays in plaintext.
Since v0.72.0 you can see which ones those are. The token list in Settings → Access shows
a last-used time per row, and you can revoke from there. Tokens created in the UI are
never plaintext at rest.

### Origin and framing controls

| Variable | Default | Description |
|---|---|---|
| `LANTERN_WS_ALLOWED_ORIGINS` | *(empty)* | Comma-separated origins allowed to open a WebSocket, in addition to the dashboard's own host. Empty means same-host only. |
| `LANTERN_ALLOWED_ORIGINS` | *(empty)* | Comma-separated origins allowed to call the **gated** API cross-origin. Empty means same-origin only. The anonymous surface (`/api/public/*`, `/api/badge/*`, `/metrics`) is always readable from any origin. |
| `LANTERN_FRAME_ANCESTORS` | `'self'` | The CSP `frame-ancestors` source list. Set this to embed the dashboard in an iframe on another origin. |
| `LANTERN_TRUSTED_PROXIES` | *(empty)* | Comma-separated CIDRs or bare IPs whose `X-Forwarded-For` Lantern believes. Empty means the header is ignored. See below. |
| `LANTERN_DISABLE_TOTP` | *(unset)* | Any non-empty value bypasses two-factor auth for every account. Your way back in after losing an authenticator. |

### Trusted proxies

Lantern needs an address for a request twice: to throttle sign-in attempts, and to record
who did what in the audit log. By default that's the connection's own peer. Any client can
send `X-Forwarded-For`, so believing it unconditionally would hand every request a fresh
throttle bucket and the throttle would stop existing.

Behind Caddy, Traefik, nginx or a Cloudflare tunnel, the peer is the proxy on every
request. One person's failed sign-ins then lock out the whole installation, and every
audit row records the same useless address. Name the proxy and Lantern reads the forwarded
chain instead:

```yaml
environment:
  # Docker bridge network, or wherever your proxy actually connects from.
  - LANTERN_TRUSTED_PROXIES=172.16.0.0/12
```

The chain is walked **from the right**, discarding hops that are themselves trusted
proxies. The right end is what the proxy appended, and the only end an outside caller
can't forge. The first address that isn't one of yours is the client. Anything further
left came from the client and is ignored. `X-Real-IP` is read only when a trusted peer
sends no `X-Forwarded-For` at all.

Get the range wrong in the permissive direction and you're back to a forgeable throttle
key. Name the proxy's actual address, not `0.0.0.0/0`.

### Two-factor authentication

Any account can enrol from **Settings → Access**. Enrolment takes two steps: the setup key
is issued first, and only a working six-digit code switches it on, so a mistyped key
fails now instead of at your next sign-in. Turning it off again needs the password *and* a
current code.

An account with 2FA on **cannot authenticate over HTTP Basic Auth**. `curl -u` has nowhere
to put a code, so accepting it would bypass the thing you just turned on. Use a
[scoped API token](#service-api-tokens) for scripts.

There are no recovery codes. If you lose the authenticator, set `LANTERN_DISABLE_TOTP=1`
on the process and restart. That bypasses the second factor for every account, and you can
remove the enrolment from the UI. Whoever runs Lantern already has the host.

### Service API tokens

A token scoped to one service. It can `POST /api/status` for that service, run
diagnostics, and reach `/api/services/<its own service>/…`. Nothing else: not the admin
routes, not another service, and not minting another token.

Create them in **Settings → Access**. The token is shown once, at creation, and only its
SHA-256 hash is stored. There's no way to recover it afterwards, so if you lose it, revoke
it and issue a new one. Each row records when it was last used.

Use these instead of the installation-wide `LANTERN_AUTH_TOKEN` for anything that only
speaks for one service:

```bash
curl -X POST https://lantern.example.com/api/status \
  -H "Authorization: Bearer $LANTERN_SERVICE_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"service_name":"backup-job","status":"up","message":"nightly complete"}'
```

### Service dependencies

Name a service's parent in **Settings → Access** and its outage alert is suppressed while
that parent is already down. One page about the router instead of fifteen about everything
behind it.

This is an alerting rule, not a status rule. The child still records the outage, still
shows red, and still counts it against its own uptime. Only the notification is dropped.
Suppression walks the whole ancestor chain, so a container on a host that depends on a
down router is suppressed too.

One parent per service. A homelab dependency is a chain: internet, router, host,
container. Make it a set and the rule needs a policy nobody wants to configure (all
parents, or any?). Cycles are refused when you save the edge.

WebSocket handshakes are accepted from the dashboard's own host, from anything listed in
`LANTERN_WS_ALLOWED_ORIGINS`, and from clients that send no `Origin` header at all.
Browsers always send one, so an absent header means a script or a CLI rather than a
cross-site page. Before v0.61.0 every origin was accepted, which let any website you
visited open a socket to your Lantern and read the live feed.

Cross-origin API access works the same way, and since v0.71.0 so does its default. Lantern
used to send `Access-Control-Allow-Origin: *` on every route. On an install with no
credentials configured, which is the documented default, that let any page the operator
happened to visit read and drive their Lantern from the browser: the service inventory,
container metadata, monitor config, `DELETE`. Cookies were never the issue.
`SameSite=Strict` stops those, and an install with no credentials has no cookie to send.
The API just answered everybody.

The wildcard now covers only the surface meant to be read from elsewhere: the status-page
API, the embeddable badge and `/metrics`. To reach the gated API from another origin, name
it:

```yaml
environment:
  - LANTERN_ALLOWED_ORIGINS=https://home.example.com
```

Framing works the same way. The dashboard sets `frame-ancestors 'self'` and
`X-Frame-Options: SAMEORIGIN`, so it embeds on its own origin and nowhere else. If you
show Lantern inside a homepage app on a different port, name that origin:

```yaml
- LANTERN_FRAME_ANCESTORS=http://homepage.local:3000
```

Setting anything other than the default drops the `X-Frame-Options` header, which can't
express an allowlist.

### Hardening notes

The HTTP server sets `ReadHeaderTimeout` (10s), `ReadTimeout` (30s) and `IdleTimeout`
(120s), so nobody can hold a connection open forever part-way through a request.
`WriteTimeout` is unset, because `GET /api/backup` streams the whole database and can
legitimately run long on a slow link. `SIGTERM` and `SIGINT` drain in-flight requests for
up to 15 seconds before the process exits, so `docker compose down` doesn't cut a SQLite
write in half.

Every response carries `Content-Security-Policy`, `X-Content-Type-Options: nosniff` and
`Referrer-Policy: no-referrer`. The CSP allows inline scripts and styles, since the
dashboard ships as one self-contained `index.html`. What it does enforce is that nothing
loads from, or connects to, another origin.

Request bodies are capped at 64 KiB for `POST /api/status`, 1 MiB for
`POST /api/diagnostics` (log dumps), and 4 KiB for configuration writes. Anything larger
is a `400`.

The SQLite pool is bounded at 8 connections. SQLite has one writer, so a bigger pool just
spends connections queueing for the same lock.

All of that bounds resource exhaustion from slow or abandoned connections. None of it is a
rate limiter or a WAF. Lantern still expects a trusted network or a reverse proxy in
front.

## TLS certificate expiry

HTTPS active monitors read the peer certificate on every check and record its
expiry date, then classify how much validity is left.

| Variable | Default | Description |
|---|---|---|
| `LANTERN_CERT_WARN_DAYS` | `30` | Below this, the check message carries an expiry notice. |
| `LANTERN_CERT_CRITICAL_DAYS` | `7` | Below this, the service is additionally marked `degraded`. |

| Days remaining | `cert_status` | Effect on the service |
|---|---|---|
| more than the warning threshold | `ok` | none |
| at or below the warning threshold | `warning` | expiry noted in the check message |
| at or below the critical threshold | `critical` | message, and an `up` service becomes `degraded` |
| negative | `expired` | service is marked `down` |

Degrading on `critical` is deliberate: a certificate days from expiry is an
outage with a start date already scheduled, and degrading is what turns it into
one alert now rather than a surprise later. `expired` marks the service `down`
because verification is already failing for real clients even though Lantern's
own probe still got an answer.

A critical threshold above the warning one would mean a certificate went
critical before it ever warned; that pair is clamped at startup with a log line
rather than refused.

## Per-service alert routing

By default every status change notifies every configured webhook channel. A
service can instead name the channels it should use:

```bash
curl -X PUT http://localhost:7654/api/services/db/alerts \
  -H "Authorization: Bearer your_token_here" \
  -H "Content-Type: application/json" \
  -d '{"channels": ["discord", "gotify"]}'
```

Valid channels are `discord`, `telegram`, `gotify` and `generic`. A service with no route,
or one whose route is cleared with an empty list, alerts on every configured channel.
That's what Lantern did before routing existed, so upgrading changes nothing until you opt
a service in.

Clearing a route restores alerting everywhere. It doesn't silence the service. Maintenance
mode is what silences a service.

## Announcements

An announcement banner pins to the top of the dashboard and the public `/status`
page. Reading it is always anonymous; publishing and dismissing require admin.

Publish it from **Settings → Announcement**: pick a severity, write a title and an
optional detail line, and press Publish. The panel shows what is currently live
and prefills the form with it, so amending the wording is an edit rather than a
retype. **Take down** removes it, as does the ✕ on the banner itself.

From the API:

```bash
curl -X POST http://localhost:7654/api/banner \
  -H "Authorization: Bearer your_token_here" \
  -H "Content-Type: application/json" \
  -d '{"level": "warning", "title": "Storage migration", "body": "02:00-04:00 UTC."}'
```

Levels are `info`, `warning` and `critical`. Only one announcement is live at a time, so
posting a new one takes down whatever was showing. Dismissing records a timestamp instead
of deleting the row, which means you can still reconstruct what was announced and when.

## Notification quiet hours

A single installation-wide window during which alerts either go quiet or get
batched. Configure it at **Settings → Alerts & Webhooks → Quiet Hours**, or
through [`GET|PUT /api/notifications/schedule`](API.md).

- **Mute** drops notifications inside the window, the way per-service maintenance mode
  already does, but scheduled and installation-wide.
- **Digest** queues them instead, then sends one combined message per channel as soon as
  the window closes, following each service's
  [alert routing](#per-service-alert-routing). A background flusher checks every minute.

Times are minutes past midnight **UTC**, 0-1439. A window can wrap past midnight:
22:00-08:00 is `start_minute: 1320`, `end_minute: 480`. A window whose start equals its
end is never active, and neither is a disabled one.

This sits alongside per-service maintenance mode rather than replacing it. Both are
independent suppression paths into the same dispatch, and a service in maintenance stays
silent whatever the schedule says.

Switching mode, or turning quiet hours off, never strands queued events. The flusher
drains the queue when the window closes, whatever the mode is by then.

## Status page branding

Override the name, logo and default accent in the header. The dashboard and the public
status page are one HTML page, so both follow. **Settings → General → Branding**, or
[`GET|PUT /api/branding`](API.md#getput-apibranding).

- **Name** replaces "Lantern" in the header and the browser tab title.
- **Logo URL** must be an `http(s)` URL with a host. The value ends up in an `<img src>`,
  so `javascript:` and `data:` are refused. The CSP is widened by that one origin and
  nothing else, which is enough for an externally hosted logo without opening the page to
  every image host.
- **Default accent** applies to visitors who haven't picked their own. A personal choice
  always wins.

Writes are admin-level. A scoped API token is refused, since branding is
installation-wide. Reads are anonymous on `/api/public/branding`, which is what the public
status page uses.

Custom domains aren't application state. See [Custom Domains](CUSTOM_DOMAIN.md).

## Audit log

A persisted record of administrative actions, at **Diagnostics → Audit Log** or
[`GET /api/admin/audit-log`](API.md). Each entry records who, what, the target,
success or failure, the source IP, and when.

Covered: logins (success **and** failure), credential changes, account create /
update / delete, service deletion, group, alert-route and monitor edits,
maintenance toggles, webhook channel changes (channel *names* only, never the
URLs), branding and quiet-hours changes, config imports, and Docker container
restarts.

The actor is the signed-in username, `token:<service>` for a scoped API token, or `admin`
for the `LANTERN_AUTH_TOKEN` bearer credential, which names no account. Behind a reverse
proxy the IP is the proxy's unless you set
[`LANTERN_TRUSTED_PROXIES`](#trusted-proxies).

Entries outlive whatever they name. Deleting a service doesn't erase the record that it
was deleted. Admins and owners can read the log; viewers can't.

## Service groups

Assign a service to a group from its detail drawer, or with
`PUT /api/services/{name}/group`. Groups drive the dashboard's grouped view and
its filters.

Each group header carries a rollup of what's underneath it, on the same worst-status-wins
ranking the rest of the dashboard uses (`down` > `degraded` > `up` > `unknown`), so a
collapsed group still tells you something inside it is wrong. Maintenance shows on the
header only when nothing under it is down or degraded. A paused check must never mask a
real outage.

## Configuration export and import

`GET /api/config/export` serialises what Lantern watches and how it alerts as portable
JSON: services, groups, active monitors, alert routes, maintenance flags and webhook
channels. Status history is left out. It's an observation rather than configuration, and
`GET /api/backup` already gives you a full snapshot.

**Secrets are redacted by default.** Webhook URLs come back as `__REDACTED__` unless you
pass `?include_secrets=true`. A Discord webhook URL or a Telegram bot URL is the
credential, so an export carrying them is as sensitive as a database backup and much
easier to paste into an issue by accident.

`POST /api/config/import` applies an export. It's additive and idempotent: it upserts what
the file describes and never deletes what the file omits, so it's safe against a populated
instance and running it twice changes nothing the second time. A field still holding
`__REDACTED__` is skipped rather than written, so re-importing a redacted export won't
overwrite a working webhook with the placeholder.

**Since v0.72.0 it's all-or-nothing.** The whole payload is validated before anything is
written, so a file with an unknown monitor type or an invalid target comes back as **400**
with a `problems` array and changes nothing. The writes then run in one transaction, so a
database failure rolls back completely. Before this, an invalid entry showed up in a
`skipped` array next to `"status": "ok"` and a 200, with everything else already applied,
which left the instance matching neither the file nor its previous state while reporting
success.

## Observability

| Endpoint | Description |
|---|---|
| `GET /metrics` | Prometheus text-format metrics: `lantern_service_status`, `lantern_service_uptime_ratio{range="7d"\|"30d"}`, `lantern_incident_count`. Always unauthenticated (same data `/api/public/services` already exposes). |
| `GET /api/docs` | A reference page listing every route, method, and example payload. |
| `GET /api/badge/{service}.svg` | Embeddable SVG status badge. Always unauthenticated. |

## Webhooks

See the [Webhooks Setup Guide](WEBHOOKS.md) for details on `LANTERN_WEBHOOK_*` environment variables.

### Alert flap dampening

Outage notifications are dampened so a single bad check does not page anyone:

- A `down` notification fires only once **two consecutive** checks report `down`.
- It fires **once per outage**, not once per failing check.
- A recovery notification fires only if the outage before it was actually announced. So a
  single-beat flap produces nothing at all, rather than a down alert followed a second
  later by a recovery.
- Transitions that don't involve `down`, `up` → `degraded` for instance, still notify
  immediately.

Dampening counts *checks*, not time, so the delay before an alert depends on your polling
interval. With the default 60s Docker poll, a confirmed outage notifies about a minute
after the first failure.
