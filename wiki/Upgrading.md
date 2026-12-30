# Upgrading

## OSS 2.1.0

Before starting the new binary or image, back up the complete session database and instance configuration. Stop the service while taking a consistent SQLite backup, or use a consistent PostgreSQL database backup.

- Building from source requires Go 1.26.
- On first startup, whatsmeow migrates its device schema from 14 to 15. Replacing the binary with an older version does not reverse this migration. Rollback requires the corresponding pre-upgrade database backup; do not run old and new versions against the same database.
- The default HTTP write timeout is 90 seconds. Upstream send timeouts return HTTP 504; malformed recipients are rejected before sending. Avoid blindly retrying a message after a timeout because delivery may be uncertain.
- Deleting an already absent instance through `DELETE /admin/instances/{id}` returns 204.
- `publishEvents: false` suppresses data events, but not system events. Unset remains enabled.
- Media decrypt concurrency defaults to 2 across the process; `WSAPI_MEDIA_MAX_CONCURRENT_DOWNLOADS=0` disables the cap.

## OSS 3.0.0

- Optional Click-to-WhatsApp `adReferral` metadata is projected for text and media messages. Media messages also report `ephemeralExpiration`.

## OSS 3.2.0

Before starting the new binary or image, back up the session database: on first startup whatsmeow migrates its device schema from 15 to 16, and an older binary cannot use the migrated database.

- Passkey pairing: new `/session/passkey` endpoints and `passkeyStatus` on `GET /session/status`. Clients that poll `GET /session/qr` or `GET /session/pair-code/{phone}` must handle `409` and stop polling while `passkeyStatus` is `required`, `submitted` or `confirmation_required`.
- `DELETE /admin/instances/{id}` can return `409` while another delete of the same instance is running; retry until `204`.
- `POST /groups` no longer requires `participants`.
- Sends fail after `whatsmeow.sendTimeout` (default 20s) instead of whatsmeow's 75s fallback.
- Instances with history sync off request only 1 day / 10 MB of history when pairing. Enable `historySync` before pairing if you need the full history.

Cloud Account APIs and SSE delivery are separate Cloud features. The OSS administrative API remains `/admin/instances`; event delivery is via webhooks or Redis Streams.

## OSS 3.3.0

- Media `url` fields that resolve to loopback, private, link-local, CGNAT, unspecified or multicast addresses are rejected with `400`, and only `http`/`https` URLs are accepted. If you send media from a server on your own network, set `WSAPI_MEDIA_ALLOW_PRIVATE_URLS=true` (`mediaAllowPrivateUrls: true`) and make sure every API caller is trusted.

## OSS 3.3.1

- Paired instances that cannot reach WhatsApp at startup now keep retrying in the background. If you alert on the log line `failed to connect whatsapp`, note that it is no longer logged for errors that are retried; look for `Initial connection failed but reconnecting in background` and `Error reconnecting after autoreconnect sleep` instead.

## OSS 3.3.2

- **`PUT /admin/instances/{id}/config` replaces the whole configuration and takes effect immediately.** Fields you leave out go back to their global defaults. If you omit `webhookUrl` and there is no global default, webhook delivery stops at once, system events included; before, it went on until the instance was restarted. Check that your integration sends every field you want to keep, not only the ones that change.
- You no longer need to restart an instance after changing `webhookUrl`, `signingSecret`, `eventFilters` or `publishEvents`. A `historySync` change still needs a restart to start or stop caching messages.
- Do not disable publishing or remove the webhook while a `POST /session/flush-history` is running: the history still to be sent is discarded.

## OSS 3.4.0

- **History sync now runs in turns.** By default the server processes one history chunk at a time across all instances, which keeps memory bounded. If several instances pair at the same time, `initial_sync_finished` can arrive later for some of them, and so can the answers to `POST /chats/{chatId}/messages`. If you wait for them with a timeout, check that it is long enough.
- To sync several instances in parallel, raise `WSAPI_HISTORY_SYNC_CONCURRENCY` (`historySyncConcurrency`, default `1`), at the cost of memory. `0` removes the limit, so instances no longer wait for each other, as before 3.4.0; each instance still processes its own chunks one at a time.
- **Do not restart an instance or the server during a history sync.** The chunks still queued are dropped and are not requested again. After pairing an instance with `historySync` enabled, wait for `initial_sync_finished` first.
- Cached history now lasts 24 hours instead of 1 hour, so you have more time to call `POST /session/flush-history`. History that is never flushed takes up database space for longer.

## OSS 3.5.0

- **`message_history_sync` can now arrive with `"messages": []`.** If you consume this event, you can receive an empty array in answer to `POST /chats/{chatId}/messages`: it means you reached the end of the chat's history. Before, no event was sent in that case. Make sure your code accepts the empty array (for example, that it does not read the first message without checking) and stops requesting more pages of that chat. Events from `POST /session/flush-history` are never empty.
- Not receiving an event still does not mean the end of the history: the phone may be offline, or may have older messages that it did not send. See [History Sync](History-Sync).
- `POST /chats/{chatId}/messages` accepts an optional `lastMessageTimestamp`, the RFC 3339 timestamp of the oldest message you already have. We recommend sending it: without it, the phone does not answer when it does not know the message's ID. You do not have to change existing requests: without the field, the request works as before.

## OSS 4.0.0

**Check before upgrading.** This version rejects requests that earlier versions accepted:

| Check whether you | What happens now | How to go back |
|---|---|---|
| Send requests over 1 MB without media | `413` | `WSAPI_MAX_REQUEST_BODY_SIZE=0` |
| Send media files over 100 MB | `413` | `WSAPI_MEDIA_MAX_FILE_SIZE=0` (also removes the limit on downloads) |
| Send or download several media files at once | `503` with `Retry-After: 5` if no slot is free in 15 seconds | `WSAPI_MEDIA_MAX_CONCURRENT_DOWNLOADS=0` (also removes the limit on downloads) |
| Run the container with a read-only root filesystem | Media sends fail with `500` unless `/tmp` is writable | No setting: mount a writable volume or `tmpfs` on `/tmp` |
| Have an unstable connection to WhatsApp | `504` if a media upload makes no progress for one minute; the message is not sent, so you can retry it | No setting |

If you use the `latest` image tag, the next pull installs this version. To stay on the previous one, use `wsapichat/wsapi:3.5.0`.

In detail:

- **Request bodies are capped (`413`).** Routes without media accept up to 1 MB. If you send larger ones (for example, `POST /users/check` with tens of thousands of numbers, or a large `jpegThumbnail`), raise `WSAPI_MAX_REQUEST_BODY_SIZE`, or set it to `0` for no limit, as before.
- **`WSAPI_MEDIA_MAX_FILE_SIZE` now applies to media sends too, not only to `/media/download` (`413`).** The default is 100 MB. If you had lowered it for downloads, sends now get the same limit. Raise it to send larger files, or set it to `0` for no limit; that also removes the limit on downloads.
- **Media sends now take turns (`503`).** They share the slots of `WSAPI_MEDIA_MAX_CONCURRENT_DOWNLOADS` (default 2) with `/media/download`, and a request that gets no slot in 15 seconds is answered with `503` and `Retry-After: 5`. Make sure your client retries it, or raise the number of slots. `0` removes the limit, as before for sends; that also removes the limit on downloads.
- **Changes with no setting to undo them:** a media `url` over 50 MB is answered with `413` instead of `400`; a body with content after the JSON object is rejected with `400` instead of having the extra content ignored; group and community pictures over 50 megapixels (8192 x 6144 pixels) are rejected with `413`.
- **An upload to WhatsApp that makes no progress for one minute is answered with `504`**, and the message is not sent. Before, the request waited without a limit. Slow uploads that keep moving are not cut.
- **Media sends now need a writable temporary directory** (`/tmp` by default) with free space for the file. Check this if your container has a read-only root filesystem. Without it, requests are answered with `500`.
- Memory per media request is much lower. See [Memory and disk per media request](Configuration#memory-and-disk-per-media-request) to size a small server.
