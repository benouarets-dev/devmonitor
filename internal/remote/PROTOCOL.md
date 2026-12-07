# devmonitor link protocol (v2)

One long-lived WebSocket (RFC 6455) per spoke carries task file snapshots and
messages between a spoke and the hub (the machine that runs the dashboard).

## Connection

- URL: `push_url` with `http` replaced by `ws` (`https` by `wss`) plus `/v2/link`,
  for example `ws://192.168.1.24:8791/v2/link`.
- The hub checks the client address against `receive_allow` (403 otherwise) and
  `Authorization: Bearer <token>` in constant time (401 otherwise) before it
  upgrades. A hub without the endpoint (the Python version) answers 404: the spoke
  then uses the v1 HTTP endpoints and tries `/v2/link` again every 5 minutes.
- Every frame is a JSON object in one text message, at most 4 MiB.
- The spoke pings every 20 s. Both sides end the link when no frame (pongs
  included) arrived for 60 s.
- The spoke reconnects with exponential backoff, 1 s to 60 s, ±25 % jitter, reset
  after a link was welcomed. On macOS a Local Network block (errno 65, "No route to
  host") waits 300 s and the status carries the hint text.
- One link per host: a newer link of the same host replaces the older one.

## Frames

| Direction    | Frame                                                                  | Meaning                                                    |
|--------------|------------------------------------------------------------------------|------------------------------------------------------------|
| spoke → hub  | `{"type":"hello","host":H,"version":2}`                                | first frame; H is a valid host name (safe, ≤ 64, no `--`)   |
| hub → spoke  | `{"type":"welcome","host":HUB,"version":2}`                            | link is up                                                 |
| spoke → hub  | `{"type":"snapshot","files":{NAME: FILE, …}}`                          | full set of the spoke's task files; replaces the host's set |
| hub → spoke  | `{"type":"snapshot_ok","written":N,"removed":N}`                       | snapshot applied                                           |
| both         | `{"type":"msg","id":ID,"from":A,"to":B,"text":T,"sent_at":S}`          | one message (see package mail for the fields)              |
| both         | `{"type":"ack","id":ID,"status":S,"error":E}`                          | receiver is done with ID; hub → spoke carries the outcome  |
| spoke → hub  | `{"type":"peers_req","req":R}`                                         | ask for the addressable sessions                           |
| hub → spoke  | `{"type":"peers","req":R,"peers":[{"address","status","cwd"}]}`        | answer to R                                                |
| both         | `{"type":"error","error":E,"ref":REF}`                                 | refused frame; REF is `hello`, `snapshot`, a message id or a type |

A bad `hello` gets an `error` frame and close code 1008. Unknown frame types get an
`error` frame; the link stays up.

## Snapshots

- The spoke sends a snapshot right after the welcome, whenever its files change
  (checked every 2 s and on `Spoke.Notify`) and at least every 60 s, which keeps the
  host fresh on the hub.
- The hub applies it like `POST /v1/snapshot`, with the host the link said hello as:
  file names must be `<prefix>*.json` and safe, each file a devmonitor task file
  (`generator` = `devmonitor`, a `tasks` list), at most 200 files; `host` is forced,
  `owner` capped at 100 characters, files written only when changed, the host's other
  `remote-<host>--*` files removed, and `state/remote/<host>.json` records `last_push`,
  `client`, `files` and `protocol` (`v2` or `v1`).
- Hosts silent for `remote_stale_after` lose their files (`remote.Cleanup`).

## Messages and delivery guarantee

At-least-once delivery with deduplication by message id on the receiver:

- Sender side, a message stays on disk until the receiver acknowledges it: the hub
  keeps it in `mail/out/<host>/`, the spoke in `mail/outbox/` (both expire after 1 h).
- Each message is sent once per link. When a link drops before the ack, the next link
  sends every unacknowledged message again.
- The hub pushes queued messages as soon as the link is up, when one arrives for that
  host, and every second (messages queued by other processes such as the CLI).
- The receiver remembers the ids it handled (with their outcome) for 1 h in
  `mail/seen-<hub|spoke>.json`; a repeated id is acknowledged again without a second
  delivery, so a message arrives exactly once in practice.
- The spoke delivers into the target session's inbox, or into `mail/pending/` when the
  session is not live yet (retried by `mail.RetryPending`, 1 h). A spoke that cannot
  store the message does not ack it.
- The hub routes a spoke's message like `POST /v1/messages`: into a local inbox or into
  the target host's queue. A user error (invalid address, no live session) is final and
  comes back in the ack's `error`; a write failure is not acknowledged (the spoke sends
  it again on the next link). The spoke records the ack's outcome in
  `mail/sent/<id>.json`, where `mail.Send` (the CLI) picks it up.

## v1 endpoints (kept for Python spokes and as the fallback)

```
POST /v1/snapshot        {"host": H, "files": {...}}
POST /v1/messages        one message, delivered or queued for its host
GET  /v1/messages?host=H messages queued for host H (up to 100)
POST /v1/messages/ack    {"host": H, "ids": [...]}
GET  /v1/peers           addressable sessions on all hosts
GET  /v1/health          {"ok": true}, no token
```

Bodies need a Content-Length of at most 4 MiB (413 otherwise). Errors are
`{"error": "..."}` with 400, 401, 403, 404 (unknown path, or no live session), 413 or
500.
