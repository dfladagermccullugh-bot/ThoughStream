# ThoughStream

A frictionless, self-hosted, shared idea board. One Go binary. SQLite. Vanilla JS PWA. Mobile-first.

The goal: get the thought down before you've finished thinking it.

## What it is

- Shared rooms at `/r/<slug>`. URL knowledge = access. No login.
- Per-room, per-browser color assigned automatically (no name needed).
- Append-only stream. 60-second self-undo for typos.
- Tap any note to copy it. **copy** button copies the whole room.
- Auto-linked URLs. No other formatting.
- Real-time via Server-Sent Events.
- Installable PWA, works offline (queued posts replay on reconnect).
- Optimistic render — your text is on the page before the server replies.

## Run locally

```sh
go build -o thoughstream .
./thoughstream -addr :8080
```

Open `http://localhost:8080` — you'll be redirected to a fresh room.

## Run in production (single VM)

You only need `thoughstream`, a domain, and ports 80/443 open.

```sh
./thoughstream -domain your.host.tld -db /var/lib/thoughstream/data.db -certs /var/lib/thoughstream/certs
```

`-domain` switches it into HTTPS mode: it serves `:443` with a Let's Encrypt
cert (via `acme/autocert`) and serves `:80` for ACME http-01 + redirect.

### systemd

```ini
# /etc/systemd/system/thoughstream.service
[Unit]
Description=ThoughStream
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/thoughstream -domain your.host.tld -db /var/lib/thoughstream/data.db -certs /var/lib/thoughstream/certs
Restart=on-failure
RestartSec=2
User=thoughstream
Group=thoughstream
StateDirectory=thoughstream
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
```

Updates: `scp thoughstream you@vm:/usr/local/bin/ && ssh you@vm systemctl restart thoughstream`.

## Flags

| flag | default | meaning |
| --- | --- | --- |
| `-addr` | `:8080` | HTTP listen address (used when `-domain` is not set) |
| `-domain` | (empty) | If set, serve HTTPS via Let's Encrypt for this domain |
| `-db` | `thoughstream.db` | SQLite database path (WAL mode) |
| `-certs` | `certs` | autocert cache directory |

## API

| method | path | purpose |
| --- | --- | --- |
| `GET` | `/` | Redirects to a fresh `/r/<slug>` |
| `GET` | `/r/{slug}` | App shell |
| `GET` | `/api/r/{slug}/notes?since=<id>&limit=<n>` | List notes |
| `POST` | `/api/r/{slug}/notes` | Create note `{client_id, body}` (idempotent on `client_id`) |
| `DELETE` | `/api/r/{slug}/notes/{client_id}` | Self-undo within 60s |
| `GET` | `/api/r/{slug}/stream` | SSE: `event: note` / `event: delete` |

Identity is an HttpOnly cookie set on first request; clearing cookies = new identity.

## Footprint

- Idle RSS: ~5 MB.
- Single static binary (~17 MB unstripped, ~12 MB stripped).
- One process, one SQLite file, no other moving parts.
- No CGO — cross-compiles trivially: `GOOS=linux GOARCH=amd64 go build`.

## Backups

For a small VM, just `litestream replicate /var/lib/thoughstream/data.db s3://...`.
Or `cron`: `sqlite3 data.db ".backup /backup/$(date +%F).db"`.

## Trade-offs (intentional)

- URL knowledge = write access. Slugs are 60-bit random. Treat them as secrets.
- Append-only with 60s self-undo. No edits.
- One process means HTTPS termination and SQLite share fate. Acceptable at this scale; systemd restarts on crash.
- SQLite single-writer is fine for dozens of friends typing concurrently. Reconsider only above hundreds of writes/sec.
