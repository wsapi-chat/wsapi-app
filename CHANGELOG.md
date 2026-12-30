# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/), and this project adheres to [Semantic Versioning](https://semver.org/).

## [Unreleased]

## [4.0.0] - 2026-12-30

### Changed

- **BREAKING: request bodies are capped, and larger ones get `413`.** Routes without media accept up to 1 MB (`maxRequestBodySize`, `WSAPI_MAX_REQUEST_BODY_SIZE`). Media routes accept the base64 size of a `WSAPI_MEDIA_MAX_FILE_SIZE` file plus some room, about 142.7 MB by default. Before, there was no limit. To go back, set `WSAPI_MAX_REQUEST_BODY_SIZE=0` and `WSAPI_MEDIA_MAX_FILE_SIZE=0`
- **BREAKING: `WSAPI_MEDIA_MAX_FILE_SIZE` (default 100 MB) now also applies to media sends**, which get `413` over it. Before, it only applied to `/media/download`. Set it to `0` for no limit; this also removes the limit on downloads
- **BREAKING: media sends share the slots of `WSAPI_MEDIA_MAX_CONCURRENT_DOWNLOADS` (default 2) with `/media/download`.** Status posts, pictures, `PUT /users/me/profile` and `POST /newsletters` use them too. A request that gets no slot in 15 seconds, downloads included, is answered with `503` and `Retry-After: 5`. Before, sends had no limit and downloads waited without one. Raise the number of slots if you send media in bursts, or set it to `0` for no limit on either
- **BREAKING: a media `url` over 50 MB gets `413` instead of `400`.** The limit is the same, or `WSAPI_MEDIA_MAX_FILE_SIZE` if lower. This cannot be undone with a setting
- **BREAKING: a request body with content after the JSON object gets `400`.** Before, the extra content was ignored. This cannot be undone with a setting
- Group and community pictures over 50 megapixels (8192 x 6144 pixels) get `413` before being decoded, so a tiny file that declares huge dimensions no longer exhausts memory. This cannot be undone with a setting
- Media uploads to WhatsApp that make no progress for one minute get `504`, and the message is not sent. Before, they waited without a limit. Uploads that keep moving are not cut, however slow, and media routes keep the connection open up to 15 minutes longer than `writeTimeout` to answer them
- Media requests that fail because the temporary directory is not writable or the disk is full get `500`, with the cause in the log. Before, downloads answered `400` with the path of the file
- Two failures during a media upload to WhatsApp changed their response code. If the client disconnects, the request is logged as `499` instead of `400`. If WhatsApp does not answer when the server renews its media connection, the response is `504` instead of `400`
- The error for invalid base64 in `data` is now `invalid request body: illegal base64 data at input byte N`. Before, it had no `invalid request body: ` prefix. It is still a `400`
- Media sends now need a writable temporary directory with free space for the file, as `/media/download` already did. Check this if your container has a read-only root filesystem

### Fixed

- **High memory use when sending and downloading media.** Sending a 100 MB file as base64 took about 580 MB and now takes about 236 MB; downloading one took about 240 MB and now takes about 4 MB. The [wiki](https://github.com/wsapi-chat/wsapi-app/wiki/Configuration#memory-and-disk-per-media-request) has the figures by file size and settings for small servers
- A request that declares a huge `Content-Length` no longer makes the server reserve that much memory

## [3.5.0] - 2026-12-28

### Added

- Optional `lastMessageTimestamp` (RFC 3339) on `POST /chats/{chatId}/messages`: the timestamp of the anchor message, i.e. the oldest one you already have. The phone uses it when it does not know the anchor's ID; without it, the phone does not answer in that case. Requests that omit it work as before

### Changed

- **`message_history_sync` can now arrive with `"messages": []`.** It is the answer to `POST /chats/{chatId}/messages` when the chat has nothing older than the anchor that the phone can send, so you know to stop paginating. If the phone sends no messages but reports that it still has older ones, no event is sent and a warning is logged. Before, an empty answer never produced an event. If you already consume this event, check that your code accepts an empty array (for example, that it does not read the first message without checking) and does not request another page after it. `chatId` is the requested chat, and is omitted if the phone did not name it. Events from `POST /session/flush-history` are never empty

### Fixed

- `POST /chats/{chatId}/messages` now recognizes the anchor as your own message when `lastMessageSenderId` is your `@lid`. Before, it was sent to the phone as someone else's

## [3.4.0] - 2026-12-26

### Added

- `historySyncConcurrency` (`WSAPI_HISTORY_SYNC_CONCURRENCY`, default `1`, `0` = unlimited) limits how many history sync chunks are processed at once across all instances
- Each processed history sync chunk logs `history sync chunk processed` with its timings, queue length and heap size

### Changed

- With the default `historySyncConcurrency`, instances that pair at the same time sync their history in turns, so `initial_sync_finished` can arrive later for some of them. Answers to on-demand history requests (`POST /chats/{chatId}/messages`) wait for their turn too. Raise the limit to sync in parallel, at the cost of memory
- Cached history sync messages now expire after 24 hours instead of 1 hour, so the first chunks of a long sync are still there when `initial_sync_finished` arrives. History that is never flushed takes up database space for longer
- Restarting an instance during a history sync now drops the chunks still queued. Before, the replaced client could go on processing them in the background. Wait for `initial_sync_finished` before restarting a newly paired instance

### Fixed

- **Memory spikes during history sync.** Each instance now downloads, stores and processes history sync chunks one at a time, in order. Before, each chunk was stored in a background goroutine that kept it whole in memory; on large accounts they piled up faster than they were written and could exhaust the server's memory. Live messages are not delayed. A chunk whose download takes more than 10 minutes is skipped, so a stalled download no longer blocks the rest of the history. If the time runs out while the chunk is being stored, its messages are kept, but later poll votes and encrypted edits to them cannot be decrypted

## [3.3.2] - 2026-12-24

### Fixed

- **`PUT /admin/instances/{id}/config` now changes event delivery right away.** A new `webhookUrl`, `signingSecret`, `eventFilters` or `publishEvents` was saved, but events kept using the previous values until the instance was restarted. The request replaces the whole configuration, as before: fields you leave out go back to their global defaults, and that now also takes effect immediately. A `historySync` change still needs a restart to start or stop caching messages
- If the new instance configuration cannot be saved, `PUT /admin/instances/{id}/config` still returns an error, but now leaves the instance unchanged. Before, values such as `apiKey` stayed in effect until the server was restarted
- With `WSAPI_HTTP_PROXY`, webhook deliveries of all instances share their proxy connections, and idle ones are closed after 90 seconds. Before, each instance restart could leave an open connection behind
- A `POST /session/flush-history` in progress now follows configuration updates: the events still to be sent use the new webhook URL, signing secret and `publishEvents`. If publishing is disabled or the webhook is removed meanwhile, the remaining history is discarded, so wait for the flush to finish first

## [3.3.1] - 2026-12-22

### Changed

- `failed to connect whatsapp` is no longer logged for errors that are retried (network, DNS, 5xx). Look for whatsmeow's `Initial connection failed but reconnecting in background` and `Error reconnecting after autoreconnect sleep` instead, both at error level

### Fixed

- **Paired instances now reconnect when the first connection fails at startup.** If WhatsApp could not be reached while the server was starting (DNS or network failure, 5xx), the instance stayed disconnected until it was restarted by hand. It now keeps retrying in the background, as it already did when an established connection dropped. The wait between attempts grows by 2 seconds each time, so after a long outage an instance can take a few minutes to come back; restart it to retry immediately
- Restarting, deleting or shutting down an instance now stops its background reconnect attempts. Before, they went on if the instance was offline at that moment. Stopping an instance also no longer waits for a dial in progress; if the connection is already open and in its handshake, it can still wait for that, up to 20 seconds

## [3.3.0] - 2026-11-25

### Changed

- **Media URLs can no longer reach private or internal addresses (behavior change).** The `url` field of `POST /messages/{image,video,audio,voice,document,sticker}` and `POST /status/{image,video}` is rejected with `400 url resolves to a private or internal address` when it resolves to a loopback, private (RFC 1918, `fc00::/7`), link-local (including `169.254.169.254`), CGNAT (`100.64.0.0/10`), unspecified or multicast address. The check runs on the resolved IP for every redirect. Only `http` and `https` URLs are accepted. Setups that send media from a server on their own network can restore the previous behavior with `WSAPI_MEDIA_ALLOW_PRIVATE_URLS=true` (`mediaAllowPrivateUrls`); a warning is logged at startup when it is enabled

## [3.2.0] - 2026-11-25

### Added

- **Passkey pairing** — some WhatsApp accounts now require the owner's passkey (WebAuthn) to link a companion device. New endpoints: `GET /session/passkey` (current step and the WebAuthn challenge to sign on `https://web.whatsapp.com`), `POST /session/passkey` (submit `credential.toJSON()`; `type`, `origin` and `challenge` are checked locally before forwarding), `POST /session/passkey/request` (ask WhatsApp for a challenge directly, which also allows linking with no QR at all) and `POST /session/passkey/confirm` (compatibility only — the confirmation is sent automatically). `GET /session/status` now reports `passkeyStatus`. While a step is pending, `GET /session/qr`, `GET /session/qr/text` and `GET /session/pair-code/{phone}` return `409` instead of disconnecting the session, and QR rotation is paused
- `verifiedName` on `GET /users/{phone}/profile` for verified WhatsApp Business accounts; `isVerified` is no longer always `false`
- `whatsmeow.sendTimeout` (`WSAPI_WHATSMEOW_SEND_TIMEOUT`, default `20s`) bounds how long a send waits for WhatsApp's acknowledgement
- History sync chunks are logged at info level with their type, order, progress, compressed size and conversation count

### Changed

- Groups can be created with only the paired account by omitting `participants` or passing an empty array to `POST /groups`
- When an instance has history sync off, pairing asks the phone for 1 day / 10 MB of history instead of the full history. Already paired devices are unaffected
- `DELETE /admin/instances/{id}` runs on its own 2-minute deadline (30 seconds for the WhatsApp logout), so it completes even if the caller times out. A delete that arrives while another is running returns `409` instead of `404`; retry until it returns `204`
- Debug logs attach event payloads only up to 16 KiB and log the size above that
- **whatsmeow updated to 2026-11-25**, plus minor dependency updates. whatsmeow migrates `whatsmeow_device` from schema 15 to 16 on first boot; back up the session database before upgrading. Encrypted contact statuses (sent by Android since early November) are no longer dropped and now arrive as message events. The blocklist resolves phone numbers from the server response

### Fixed

- Sends and chat picture lookups waited up to whatsmeow's 75s fallback when WhatsApp never acknowledged; they now fail at `sendTimeout` with a named error
- `POST /session/flush-history` loaded a chat's whole cached backlog into memory; rows are now streamed
- An app state full sync (e.g. right after pairing) replayed every past "delete for me" and star action as live `message_delete` / `message_star` events
- `replyTo.sender.isMe` is now `true` when a contact replies to a message sent by the paired account

## [3.0.0] - 2026-09-28

### Added

- **Click-to-WhatsApp ad attribution** — message events carry an `adReferral` object when a contact writes after clicking a Meta ad (`ctwaClid`, `sourceType`, `sourceId`, `sourceUrl`, `sourceApp`, `title`, `body`, `mediaType`, `thumbnailUrl`, `conversionSource`, `showAdAttribution`). Only emitted when the message carries real attribution data

### Changed

- Context info projection is shared by every message type — media messages now report `ephemeralExpiration`

## [2.1.0] - 2026-09-15

### Added

- **`publishEvents` per-instance flag** — set to `false` for an instance with no delivery target so its data events are not published only to be discarded. System events (`logged_in`, `logged_out`, `login_error`, `initial_sync_finished`) are always published. Unset means enabled, so existing instances are unaffected
- **Bounded media downloads** — `WSAPI_MEDIA_MAX_CONCURRENT_DOWNLOADS` (default 2, 0 disables) caps concurrent `/media/download` decrypts process-wide, with a 2-minute per-download timeout
- **Recipient validation** — `to`, `chatId` and `senderId` are validated before a send, rejecting addresses that cannot route instead of burning the full 75s ack budget

### Changed

- **Go 1.26 is now required**, along with a whatsmeow upgrade to 2026-09-09. whatsmeow migrates `whatsmeow_device` from schema 14 to 15 on first boot; back up the session database before upgrading, rolling back afterwards is not clean
- **`DELETE /admin/instances/{id}` answers `204` instead of `404`** when the instance exists in neither the store nor memory, making the endpoint idempotent
- Default HTTP write timeout raised from 60s to 90s so it outlasts whatsmeow's 75s send-ack budget
- `PublisherFactory.Create` takes an additional `publishEvents` argument (breaking for out-of-tree implementations)
- Phone validation rejects national numbers given an international prefix, since no country code begins with zero
- CI runs tests with `-race`

### Fixed

- **Stalled sends returned `400`** instead of `504`, telling callers their request was malformed and discouraging retries on a transient upstream failure
- **QR pairing could wedge an instance permanently** — reading one code and abandoning the channel let a blocking send park while holding whatsmeow's event-handler read lock, after which the client stopped handling nodes of any tag until restart
- **Instance deletes could strand a row** — the in-memory entry was dropped before the store row, so a failed store delete left the row unreachable. The manager lock also covered network calls, blocking every other instance operation for the duration
- Status updates (`PUT /users/me/profile`) stopped changing the About text after the whatsmeow upgrade
- Groups created through `POST /groups` reported `isEphemeral: true` with no disappearing timer set

### Security

- `golang.org/x/image` v0.45.0, fixing four vulnerabilities reachable from decoding client-supplied images (GO-2026-5031, GO-2026-5032, GO-2026-5062, GO-2026-5066)

## [2.0.1] - 2026-03-05

### Added

- **Instance modes** — `WSAPI_INSTANCE_MODE` config (`"single"` or `"multi"`) controls how instances are managed
- **Single mode** (default) — a fixed `"default"` instance is set up at startup with no app store needed; device session resolved from whatsmeow DB via `GetFirstDevice()`; `X-Instance-Id` header not required
- **Multi mode** — instances managed via `/admin/instances` endpoints; app store (`WSAPI_DB_*`) required for persistence; `X-Instance-Id` header required on all instance endpoints
- `SingleInstanceAuth` middleware for single mode — resolves the fixed instance without requiring `X-Instance-Id`
- `EnsureSingleInstance()` in instance manager for single mode startup provisioning
- Wiki documentation pages covering getting started, instance modes, configuration, authentication, API overview, event delivery, Docker deployment, database setup, and history sync

### Changed

- App store (`wsapi.db`) is only opened in multi mode; skipped entirely in single mode
- Instance manager accepts `nil` store in single mode with nil-guarded device state tracking
- Route registration is conditional — admin endpoints only registered in multi mode
- Updated OpenAPI spec, config examples, and environment variable documentation to reflect instance mode support

## [2.0.0] - 2025-03-04

### Added

- Multi-instance WhatsApp connections with isolated sessions, credentials, and event delivery
- Full REST API: messages (text, media, documents, stickers, contacts, locations, links, reactions), edit, delete, read receipts, pin, star
- Group management: create, participants, settings, invite links, join/leave
- Community management: create, sub-groups, participants
- Contact management: list, get, create/update, sync, block/unblock, blocklist
- Chat operations: list, info, presence, ephemeral, mute, pin, archive, read, clear, delete, business profiles
- User account management: profile (name, status, picture), presence, privacy settings
- User lookup: WhatsApp registration check (single and bulk), profiles with picture URLs
- Newsletter support: list subscribed, get info, create, subscribe/unsubscribe, mute
- Status (stories): post text/image/video updates, delete/revoke
- Media download by encoded media ID
- Call rejection for incoming calls
- Session management: connect, disconnect, QR code, pair code, logout
- History sync: cache and flush history messages on demand
- Event delivery via webhook (HTTP POST with optional HMAC-SHA256 signing) or Redis Streams (XADD)
- Event filtering per instance with system events always delivered
- Dual storage support: SQLite and PostgreSQL for both app store and device sessions
- Local chat, contact, and history sync stores with automatic lifecycle cleanup
- API key authentication for admin and instance endpoints
- HTTP proxy support for outbound requests
- PII redaction in structured logs
- Docker support with multi-stage build
- OpenAPI specifications for API endpoints and event schemas
