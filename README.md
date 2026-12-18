# aPaste

A native Go paste service for `cat file | nc host port`, with web uploads,
a branded viewer, and password-protected administration. Inspired by termbin's
workflow; this is an independent implementation, not a wrapper around fiche.

The UI follows the dark panels, blue accents and labelled sections of
awarner.co.uk and tileimagegen.uk. Assets are embedded, with no external
scripts, fonts or analytics. Paste content, settings and the admin password
hash are stored in MariaDB.

## Build and run locally

Requires Go 1.26 or later and a MariaDB database. Create the database and
dedicated user as described below, then set the connection string in your
environment. Never put real passwords in shell history or source control.

```sh
go test -race ./...
go build -trimpath -o apaste .

# Set APASTE_DB_DSN securely in your environment first.
export APASTE_PUBLIC_URL=http://localhost:8080
export APASTE_HTTP_ADDR=127.0.0.1:8080
export APASTE_TCP_ADDR=127.0.0.1:9999
./apaste
```

Open `http://localhost:8080/admin` to create the admin account using the
one-time setup token shown in the server logs. The token is sensitive, changes
on restart, and works only until an administrator is created. HTTP is for
local development only. In production, set the public URL to HTTPS and use a
reverse proxy before completing setup.

```sh
printf 'Hello from the terminal!\n' | nc -N localhost 9999
curl --data-binary @example.txt -H 'Content-Type: text/plain' http://localhost:8080/paste
```

Successful TCP uploads return one short, themed-viewer URL followed by a newline,
such as `https://paste.awarner.co.uk/aB3xY9`. TCP failures return
`ERROR: ...`, never a success-shaped URL. `-N` is the OpenBSD netcat flag for
half-closing the sending side; on other variants use `nc localhost 9999` and
wait for the idle timeout, or use the appropriate variant-specific EOF flag.

TCP input ends at EOF, a NUL byte, or the configured idle timeout after data has
arrived. A total upload deadline also applies; exceeding it rejects the paste.
Pauses longer than the idle timeout can therefore truncate slow producers:
pipe a completed file or increase the timeout. Binary/invalid UTF-8 input and
empty pastes are rejected. Text is stored and served without adding a newline.

## URLs

| Route | Purpose |
| --- | --- |
| `/` | Web upload form and netcat instructions |
| `POST /paste` | UTF-8 `text/plain` API upload, or URL-encoded `text` form field |
| `/<id>` | Branded, HTML-escaped paste viewer (the returned share URL) |
| `/<id>?full=1` | Full-page themed view, with an exit button |
| `/raw/<id>` | Explicit raw-text endpoint |
| `/p/<id>` | Compatibility alias for the themed viewer |
| `/admin` | Private paste list, deletion, branding and limits |
| `/healthz` | Process liveness (not a disk-readiness check) |

API uploads return HTTP 201, a `Location` header, and the share URL as plain
text. Browser form uploads redirect to the viewer. There is deliberately no
public paste listing. Raw HTML/SVG is served as `text/plain`, never executed.
The viewer includes Full page and View raw buttons. To fetch only the paste
body with curl or another script, use `/raw/<id>`; the share URL now serves
HTML, not raw text. Existing 24-character IDs remain readable and manageable,
including through the raw endpoint.

## Controls

In the admin portal, change:

- Site name, welcome text and accent colour.
- Pause/resume all new uploads (existing links remain readable).
- Maximum UTF-8 bytes per paste: default 1 MiB, configurable up to 16 MiB.
- Storage quota: default 1 GiB of encoded paste-equivalent bytes, up to 1 TiB.
- Stored paste count: default 10,000, up to 100,000.
- Expiry for **new** pastes: default 168 hours (7 days), from 1 to 8,760 hours.
- Upload attempts per minute per IP: default 10, shared by web and TCP.

Changes are persisted atomically and apply without restarting. Lowering limits
does not retroactively shrink/delete pastes or change their expiry. Expired
pastes immediately stop being served and are removed from MariaDB at startup and
every minute; quota can remain occupied until the next cleanup.

MariaDB stores settings, paste content and administrator credentials. The
quota counts the equivalent bytes of the previous JSON paste representation
(including metadata and escaping), not actual database table, index, binary-log,
backup or filesystem usage. Set separate database/disk quotas and monitoring
for a hard ceiling. New IDs have six
case-sensitive letters/digits, chosen using cryptographic randomness:
62^6 = 56,800,235,584 possible combinations. Collisions are retried rather
than overwriting an existing paste. Short IDs are more guessable than the old
24-character IDs: unlisted does not mean private. Paste bodies are loaded on
demand, not kept in memory. Back up the MariaDB database consistently, and
test restores.

## Native Linux deployment

Build on your server or cross-compile for its architecture with CGO disabled:

### Prepare MariaDB

On the existing server, create a dedicated database and account using a
privileged MariaDB session. The example uses a local TCP connection; choose an
appropriate account host for your deployment. Replace the placeholder with a
strong unique password **in the MariaDB client**, not in a shell command:

```sql
CREATE DATABASE apaste CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;
CREATE USER 'apaste'@'127.0.0.1' IDENTIFIED BY 'REPLACE_WITH_STRONG_PASSWORD';
GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, INDEX ON apaste.* TO 'apaste'@'127.0.0.1';
```

The application creates its own `apaste_` tables. Configure MariaDB
`max_allowed_packet` above the maximum paste size (at least 32 MiB for the
16 MiB maximum); check both server and intermediary limits. For remote
MariaDB, use `tls=true` and a trusted certificate matching the server name.
An SSH tunnel or private network alone is not a substitute for verified TLS.
Use a unique, otherwise empty database for aPaste.

```sh
CGO_ENABLED=0 go build -trimpath -o apaste .
sudo -A install -o root -g root -m 0755 apaste /usr/local/bin/apaste
# On an upgrade, back up and edit your existing environment file instead of
# overwriting it with this example.
sudo -A install -o root -g root -m 0600 deploy/apaste.env.example /etc/apaste.env
sudo -A install -o root -g root -m 0644 deploy/apaste.service /etc/systemd/system/apaste.service
```

Edit `/etc/apaste.env` with `sudo -A -e` and set `APASTE_DB_DSN` with the
database account and password. This file contains database credentials: keep
it root-owned and mode 0600. The sample uses the
[Go MySQL driver DSN format](https://github.com/go-sql-driver/mysql#dsn-data-source-name);
special characters may require care, especially around the DSN address and
query parameters. Systemd environment files are **not** shell scripts; do not
`source` them.

### Import existing file storage (optional)

Stop the old aPaste service first and take a backup of its data directory.
Before starting the new service or changing MariaDB settings, run the import
with the **same database environment** as the new service:

```sh
# Example for a systemd deployment: create a temporary one-off unit using the
# protected environment file and an explicit path to the old data directory.
sudo -A systemd-run --wait --pipe --collect \
  --property=EnvironmentFile=/etc/apaste.env \
  /usr/local/bin/apaste import-files /var/lib/apaste
```

For a manual deployment, set `APASTE_DB_DSN` and run
`./apaste import-files /absolute/path/to/old/data`. The legacy directory must
contain its existing `.lock` file, and the importer takes its exclusive lock
so a running old instance blocks the import. It validates all files and
imports settings, IDs, contents, creation times and expiry times in one
transaction; a bad file rolls back the import. It does not modify or delete
the old files. Expired pastes are imported and then cleaned up when the new
service starts. The target must have no pastes, unchanged default settings,
and no previous import. Importing again or into a populated database is
refused. The old environment-based admin hash is not imported: use web setup
to create the administrator in MariaDB.

Configure your existing HTTPS reverse proxy using
[the nginx example](deploy/nginx.conf.example). Then:

```sh
sudo -A systemctl daemon-reload
sudo -A systemctl enable --now apaste
sudo -A systemctl status apaste --no-pager
sudo -A journalctl -u apaste --no-pager -n 50
```

Open `/admin` over HTTPS and enter the setup token from the journal, then set a
new admin password. Restrict journal access; the token is a temporary secret.
Once setup succeeds, the token cannot be reused, and a restart generates a new
token only if no admin account exists.

If you lose the admin password, stop aPaste, back up the database, and have a
database administrator delete only its administrator row:
`DELETE FROM apaste_admin WHERE id=1;`. Restart the service, retrieve the new
setup token from its restricted logs and complete setup again. This resets the
admin account, not pastes or branding. Never expose the setup page without
HTTPS or share the token.

The [service unit](deploy/apaste.service) creates an isolated dynamic user,
with a read-only system, restricted syscalls, no
capabilities, and memory/task limits. It needs a reasonably recent systemd
supporting these directives. This unit is for a native Linux host, not a
container. Adjust memory/connection limits together if raising paste size.
With the largest allowed paste size, 64 concurrent URL-encoded requests can
exceed the unit's 512 MiB memory ceiling; lower connection caps accordingly.

Allow TCP 9999 through your firewall for netcat and HTTPS 443 for web access;
port 80 is optional for redirects/certificate provisioning. Do **not** expose
the HTTP backend port. Ordinary HTTP reverse proxying does not proxy netcat:
port 9999 must reach aPaste directly (or use a separate TCP proxy, with the
source-IP limitations below). Cloud/CDN HTTP proxies generally cannot proxy
arbitrary TCP ports; point a DNS-only hostname at your server if necessary.

### Environment configuration

| Variable (`APASTE_` prefix) | Default | Description |
| --- | --- | --- |
| `PUBLIC_URL` | `https://paste.awarner.co.uk` | Canonical HTTP(S) origin; no path |
| `HTTP_ADDR` | `127.0.0.1:8080` | Private web listener |
| `TCP_ADDR` | `:9999` | Netcat listener; instructions use this port |
| `DB_DSN` | required | MariaDB DSN, containing database credentials |
| `API_TOKEN` | empty | Optional 64-character lowercase hex management API bearer token |
| `TRUSTED_PROXIES` | empty | Comma-separated CIDRs allowed to supply X-Forwarded-For |
| `MAX_CONNECTIONS` | `64` | Per-listener connection cap, 1-1024 |
| `IDLE_TIMEOUT` | `3s` | TCP idle completion timeout, 1s-30s |
| `UPLOAD_TIMEOUT` | `30s` | Total upload/read deadline, at least idle timeout and at most 2m |

Use the externally reachable TCP port in `TCP_ADDR`; if NAT remaps the port,
the displayed command needs an equivalent same-port mapping. Only configure
trusted proxy CIDRs that you control. Forwarded addresses are resolved from
right to left, stopping at the first untrusted hop. The example nginx replaces
client-supplied forwarding headers. Configure any additional CDN/proxy chain
explicitly and ensure the origin cannot be bypassed.

TCP uses the socket peer IP, with **no** PROXY protocol support. A TCP proxy
that hides clients makes them share one rate limit. Users behind NAT also share
a limit. IPv6 addresses are counted individually; rotating IPv6 addresses or
distributed clients can bypass per-IP limits.

## Dashboard management API

The management API is disabled until `APASTE_API_TOKEN` is configured on the
aPaste server. Generate a unique token with `openssl rand -hex 32`, store it
in the root-only `/etc/apaste.env`, and restart aPaste. Set the same token as
`APASTE_API_TOKEN` and `APASTE_API_URL=https://paste.awarner.co.uk` in the
dashboard server's protected `.env`. The dashboard calls aPaste over HTTPS
server-to-server; it does not connect to MariaDB. Never put the token in
browser code, URLs, source control or proxy access logs. To rotate it, update
both servers and restart aPaste. Restrict `/api/v1/` at the reverse proxy to
the dashboard server's IP where practical.

Requests require `Authorization: Bearer <token>` over HTTPS. Browser-origin
requests are rejected; there is no CORS access. Invalid authentication attempts
are rate-limited per IP. The token grants full management access, so protect
it like an administrator password.

| Method and route | Response |
| --- | --- |
| `GET /api/v1/status` | Status, paste count, quota bytes and upload state |
| `GET /api/v1/pastes?page=0` | Newest-first metadata, 50 per page; no paste bodies |
| `GET /api/v1/pastes/<id>` | Paste metadata and text |
| `GET /api/v1/pastes/<id>/text` | Paste body as plain UTF-8 text |
| `DELETE /api/v1/pastes/<id>` | Delete paste; HTTP 204 |
| `GET /api/v1/settings` | Branding and upload limit settings |
| `PUT /api/v1/settings` | Replace **all** settings with the JSON object returned by GET |

JSON errors contain an `error` string. Settings writes retain the same
validation and restrictions as the admin portal. Existing public upload and
raw endpoints remain unchanged. Set `DASHBOARD_ALLOW_WRITES=true` on the
dashboard to enable its delete and settings controls.

## Protection and operational limits

- Admin passwords use salted PBKDF2-HMAC-SHA256 with 600,000 iterations.
- First-run web setup requires the one-time token from server logs; protect
  access to logs and complete setup over HTTPS. The token rotates on restart.
- Login attempts are limited to 5 per IP per 15 minutes; password hashing
  concurrency is capped. Sessions expire after 8 hours, are revoked on logout,
  and disappear on restart. Cookies are HttpOnly, SameSite=Strict, and Secure
  when the public URL uses HTTPS. There is one administrator, not user accounts.
- Admin writes require a session CSRF token and exact canonical `Origin`.
  Log in through the configured public URL, not a backend hostname.
- Connection caps, request size/time limits, bounded rate-limit/session maps,
  storage/count quotas, escaped HTML, CSP and no-sniff headers reduce exposure.
- Logs include paste IDs, sizes and admin events, not passwords, bodies or
  source IPs. Your reverse proxy may log IPs/URLs; set its retention separately.
- Netcat traffic is **unencrypted**. HTTPS does not encrypt port 9999.
- Unlisted links are bearer links, not authentication. There is no encryption
  at rest, content scanning, DDoS protection, CAPTCHA or automatic abuse review.
  Public uploads can still host harmful/illegal content or exhaust resources.
  Monitor the service and filesystem, keep OS/Go patched, provide an abuse
  contact in the welcome text, and delete reported content through the portal.
- Put the admin portal behind a VPN or proxy IP allowlist for stronger
  protection. Use firewall/provider limits for connection floods and restrict
  TCP access at the firewall if public ingestion is not appropriate.

The administrator can change the password in the portal; this revokes active
sessions. Rate limits and sessions are process-local and reset on restart.
Run a single application instance; this is not a horizontally scaled platform.

## Validation

```sh
go test -race ./...
go vet ./...
go build -trimpath -o apaste .
```

MariaDB integration tests are opt-in and require a **dedicated, completely
empty** test database whose name ends in `_test`. They create and drop their
own tables. Set `APASTE_TEST_DSN` to that database before running the tests.
