# Configuration

WSAPI is configured via `config.yaml` and/or environment variables. Environment variables always override config file values.

## Config Hierarchy

```
Defaults (compiled into binary)
  ↓ overridden by
config.yaml (if present)
  ↓ overridden by
Environment variables (WSAPI_*)
```

## Config File

Copy the example config to get started:

```bash
cp config.example.yaml config.yaml
```

### Full Reference

```yaml
server:
  port: 8080
  readTimeout: "30s"
  writeTimeout: "90s"
  shutdownTimeout: "10s"

database:
  driver: "sqlite"           # "sqlite" or "postgres"
  dsn: "./data/wsapi.db"     # SQLite path or PostgreSQL connection string

whatsmeow:
  logLevel: "warn"           # debug, info, warn, error
  pairClientType: "chrome"   # chrome, edge, firefox, opera, safari
  pairClientOs: "Windows"    # OS name shown in WhatsApp Linked Devices
  sendTimeout: "20s"         # how long a send waits for WhatsApp's acknowledgement

auth:
  adminApiKey: ""            # API key for /admin/instances

logging:
  level: "info"              # debug, info, warn, error
  format: "text"             # text or json
  redactPii: true            # redact sensitive fields from event logs

httpProxy: ""                # HTTP proxy URL for outbound requests

maxRequestBodySize: "1MB"    # body cap for routes without media; "0" = no limit
mediaMaxFileSize: "100MB"    # per-file cap for media sends and /media/download; "0" = no limit
mediaMaxConcurrentDownloads: 2 # process-wide slots shared by media sends and downloads; 0 disables the limit
mediaAllowPrivateUrls: false # let media URLs reach private/internal addresses

historySyncConcurrency: 1    # process-wide history sync chunk limit; 0 disables it

instanceMode: "single"       # "single" or "multi"

instanceDefaults:
  apiKey: ""                 # default API key for instances
  webhookUrl: ""             # default webhook URL
  signingSecret: ""          # default HMAC signing secret
  eventFilters: []           # default event filters
  publishEvents:            # false suppresses data events; unset means enabled
  historySync:               # default history sync (true/false)

eventsPublishVia: "webhook"  # "webhook", "redis", or "none"

redis:
  mode: "standalone"         # "standalone" or "sentinel"
  url: "localhost:6379"      # host:port or comma-separated sentinel addrs
  password: ""
  db: 0
  streamName: ""             # default: "stream:<instanceId>"
  tls: false
  tlsInsecure: false
  masterName: "mymaster"     # sentinel master name
  sentinelPassword: ""
```

## Environment Variables

All variables are optional — defaults are used when not set.

### Server

| Variable | Description | Default |
|----------|-------------|---------|
| `WSAPI_PORT` | HTTP port | `8080` |
| `WSAPI_INSTANCE_MODE` | Instance mode: `"single"` or `"multi"` | `single` |

### History Sync

| Variable | Description | Default |
|----------|-------------|---------|
| `WSAPI_HISTORY_SYNC_CONCURRENCY` | Process-wide limit on history sync chunks being downloaded, stored and processed at once. Each instance always processes its own chunks one at a time, in order; this limits the total across instances. Raise it to sync several new pairings in parallel at the cost of memory. `0` disables the limit | `1` |

### Media

| Variable | Description | Default |
|----------|-------------|---------|
| `WSAPI_MAX_REQUEST_BODY_SIZE` | Largest request body accepted on routes that do not carry media. `0` = no limit | `1MB` |
| `WSAPI_MEDIA_MAX_FILE_SIZE` | Largest media file accepted, in media sends and in `/media/download`. It also sets the body cap of the media routes. `0` = no limit | `100MB` |
| `WSAPI_MEDIA_MAX_CONCURRENT_DOWNLOADS` | Process-wide slots shared by media sends and `/media/download`; `0` disables the limit | `2` |
| `WSAPI_MEDIA_ALLOW_PRIVATE_URLS` | Let the `url` field of media sends reach loopback, private (RFC 1918, `fc00::/7`), link-local (incl. `169.254.169.254`), CGNAT, unspecified and multicast addresses. Enable only if you send media from a LAN server and every API caller is trusted | `false` |

Sizes take a `KB`, `MB` or `GB` suffix (binary units, whole numbers) or a plain number of bytes. A value that cannot be parsed falls back to the default.

Each media download has a two-minute timeout. `instanceDefaults.publishEvents` and per-instance `publishEvents` suppress data events when false; system events still pass. This setting has no dedicated environment variable.

Media `url` fields must be `http` or `https`. By default, URLs that resolve to the addresses listed for `WSAPI_MEDIA_ALLOW_PRIVATE_URLS` are rejected with `400 url resolves to a private or internal address`. The check runs on the IP the hostname resolves to at connect time, on every redirect. With `WSAPI_HTTP_PROXY` set, the target host is resolved and checked before each request, but the proxy resolves it again, so protection against DNS rebinding depends on the proxy's own egress rules.

#### Request and media size limits

| Limit | Default | Setting | Over the limit |
|-------|---------|---------|----------------|
| Request body, routes without media | 1 MB | `WSAPI_MAX_REQUEST_BODY_SIZE` | `413` |
| Request body, media routes | base64 size of the largest file, plus 1/16 for escaped slashes and 1 MB for the other fields (about 142.7 MB) | derived from `WSAPI_MEDIA_MAX_FILE_SIZE` | `413` |
| Media file, sent or downloaded | 100 MB | `WSAPI_MEDIA_MAX_FILE_SIZE` | `413` |
| Media file fetched from a `url` | 50 MB, or `WSAPI_MEDIA_MAX_FILE_SIZE` if lower | fixed | `413` |
| Group and community pictures | 50 megapixels (8192 x 6144 pixels) | fixed | `413` |
| Media requests at once | 2 | `WSAPI_MEDIA_MAX_CONCURRENT_DOWNLOADS` | waits up to 15 seconds, then `503` with `Retry-After: 5` |

The media routes are `POST /messages/{image,video,audio,voice,document,sticker}`, `POST /status/{image,video}`, `POST /groups/{id}/picture`, `POST /communities/{id}/picture`, `PUT /users/me/profile` and `POST /newsletters`. `jpegThumbnail` in `POST /messages/link` counts towards the 1 MB cap.

If you send media in bursts and get `503`, retry after the `Retry-After` delay or raise the number of slots. A media send holds its slot from before its body is read until the request is answered. Each step has its own limit:

- **Receiving the body:** `readTimeout` (30 seconds by default). A client that sends the headers and then nothing holds a slot for that long, and in multi mode the slots are shared by all instances: a few of these clients can delay everyone's media. If you do not trust every API caller, put a reverse proxy that buffers request bodies in front.
- **Fetching a `url`:** 30 seconds.
- **Uploading to WhatsApp:** no limit while data keeps moving, so a slow upload is not cut. After one minute without progress, the request is answered with `504` and the slot is released. The message was not sent, so you can retry it.
- **Waiting for WhatsApp to acknowledge the message:** `sendTimeout`, or 75 seconds for status posts.

Media routes can answer up to 15 minutes later than `writeTimeout`, so a slow upload still gets its response. Check that your client and proxy timeouts are long enough for the files you send.

The server answers `413` and `503` without reading the request body. Some HTTP clients keep sending the body, find the connection closed and report a network error (for example, `BrokenPipeError` in Python's `http.client`) instead of the status code.

#### Memory and disk per media request

Peak memory added by one request, over an idle server that uses about 30 MB:

| Request | 5 MB file | 16 MB file | 50 MB file | 100 MB file |
|---------|-----------|------------|------------|-------------|
| Media send with base64 `data` | 13 MB | 40 MB | 120 MB | 236 MB |
| `GET /media/download` | about 4 MB | about 4 MB | about 4 MB | about 4 MB |

As a rule, count 2.4 times the largest file for each slot, or 4 times if your client writes `/` as `\/` in JSON, because the body then needs another copy: 65 MB for a 16 MB file and 376 MB for a 100 MB one. PHP does this by default; use `json_encode($data, JSON_UNESCAPED_SLASHES)` to avoid it. With the defaults, two 100 MB sends at once need about 500 MB. Under sustained traffic Go also keeps memory from finished requests until its next garbage collection: with the defaults, six 100 MB sends, two at a time, exceeded a 768 MB container. Set `GOMEMLIMIT`, a standard Go environment variable, to about 90% of the memory available so that memory is collected in time; with `GOMEMLIMIT=460MiB` the same six sends fit in a 512 MB container. Leave extra room for your instances, chats and history sync, which these figures do not include.

On a small server:

- **512 MB:** set `GOMEMLIMIT=460MiB`, and `WSAPI_MEDIA_MAX_FILE_SIZE=50MB` or `WSAPI_MEDIA_MAX_CONCURRENT_DOWNLOADS=1` to leave room for the rest of the process.
- **256 MB:** set `GOMEMLIMIT=230MiB` and `WSAPI_MEDIA_MAX_FILE_SIZE=16MB`.

Media sends and downloads use a temporary file of about the size of the media, and requests over 1 MB sent without `Content-Length` one of the size of the body. The temporary directory (`TMPDIR`, `/tmp` by default) must be writable and have that much free space for each slot. If the container's root filesystem is read-only, mount a volume there; a `tmpfs` works too, but its contents count as memory. If the directory cannot be written to or the disk is full, the request is answered with `500` and the cause is logged.

### Database

| Variable | Description | Default |
|----------|-------------|---------|
| `WSAPI_DB_DRIVER` | Database driver (`sqlite`/`postgres`) | `sqlite` |
| `WSAPI_DB_DSN` | Database DSN | `./data/wsapi.db` |

### Authentication

| Variable | Description | Default |
|----------|-------------|---------|
| `WSAPI_ADMIN_API_KEY` | API key for `/admin/instances` (multi mode only) | |
| `WSAPI_DEFAULT_API_KEY` | Default API key for instance APIs | |

### Logging

| Variable | Description | Default |
|----------|-------------|---------|
| `WSAPI_LOG_LEVEL` | `debug`, `info`, `warn`, `error` | `info` |
| `WSAPI_LOG_FORMAT` | `text` or `json` | `text` |
| `WSAPI_LOG_REDACT` | Redact sensitive fields in event data logs | `true` |
| `WSAPI_WHATSMEOW_LOG_LEVEL` | Log level for whatsmeow | `warn` |

### WhatsApp Pairing

| Variable | Description | Default |
|----------|-------------|---------|
| `WSAPI_WHATSMEOW_PAIR_CLIENT_TYPE` | Pair client type (`chrome`, `edge`, `firefox`, `opera`, `safari`) | `chrome` |
| `WSAPI_WHATSMEOW_PAIR_CLIENT_OS` | OS name shown in WhatsApp Linked Devices (`Windows`, `Linux`, `macOS`) | `Windows` |
| `WSAPI_WHATSMEOW_SEND_TIMEOUT` | How long a send waits for WhatsApp's acknowledgement before failing | `20s` |

### Instance Defaults

| Variable | Description | Default |
|----------|-------------|---------|
| `WSAPI_DEFAULT_WEBHOOK_URL` | Default webhook URL for new instances | |
| `WSAPI_DEFAULT_SIGNING_SECRET` | Default HMAC-SHA256 signing secret | |
| `WSAPI_DEFAULT_EVENT_FILTERS` | Comma-separated event filter list | |
| `WSAPI_DEFAULT_HISTORY_SYNC` | Default history sync (`true`/`false`) | |

### Event Publishing

| Variable | Description | Default |
|----------|-------------|---------|
| `WSAPI_PUBLISH_VIA` | Event publish method: `"webhook"`, `"redis"`, or `"none"` | `webhook` |
| `WSAPI_HTTP_PROXY` | HTTP proxy URL for outbound requests | |

### Redis

| Variable | Description | Default |
|----------|-------------|---------|
| `WSAPI_REDIS_MODE` | `"standalone"` or `"sentinel"` | `standalone` |
| `WSAPI_REDIS_URL` | Host:port (standalone) or comma-separated addrs (sentinel) | |
| `WSAPI_REDIS_PASSWORD` | Redis password | |
| `WSAPI_REDIS_DB` | Redis DB number | `0` |
| `WSAPI_REDIS_STREAM_NAME` | Fixed Redis stream name | `stream:<instanceId>` |
| `WSAPI_REDIS_TLS` | Enable TLS (`true`/`false`) | `false` |
| `WSAPI_REDIS_TLS_INSECURE` | Skip TLS certificate verification | `false` |
| `WSAPI_REDIS_MASTER_NAME` | Sentinel master name | `mymaster` |
| `WSAPI_REDIS_SENTINEL_PASSWORD` | Sentinel auth password | |

## PostgreSQL Connection Strings

```bash
WSAPI_DB_DRIVER=postgres
WSAPI_DB_DSN="postgres://user:pass@localhost:5432/wsapi?sslmode=disable"
```

See [Database Setup](Database-Setup) for more details on database configuration.
