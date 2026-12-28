# History Sync

When a new device pairs with WhatsApp, the phone sends historical messages to the newly linked device. WSAPI can capture these messages and make them available via the API.

## Overview

By default, history sync messages are **not** published as events — they are only used internally for chat tracking. When `historySync` is enabled for an instance, WSAPI caches the synced messages and lets you retrieve them on demand.

> **Enable it before pairing.** How much history the phone sends is decided at pairing time. When `historySync` is off, WSAPI asks the phone for only 1 day / 10 MB of history to keep memory bounded; turning it on afterwards does not bring the full history back until the device is paired again.

## Enabling History Sync

### Via environment variable (applies to all instances)

```bash
WSAPI_DEFAULT_HISTORY_SYNC=true
```

### Via admin API (per-instance, multi mode)

```bash
curl -X POST http://localhost:8080/admin/instances \
  -H "X-Api-Key: my-admin-key" \
  -H "Content-Type: application/json" \
  -d '{
    "id": "my-instance",
    "historySync": true
  }'
```

Or update an existing instance, then restart it so it starts caching messages. The update replaces the whole configuration, so include every other field you want to keep:

```bash
curl -X PUT http://localhost:8080/admin/instances/my-instance/config \
  -H "X-Api-Key: my-admin-key" \
  -H "Content-Type: application/json" \
  -d '{
    "apiKey": "custom-key",
    "webhookUrl": "https://example.com/webhook",
    "historySync": true
  }'

curl -X PUT http://localhost:8080/admin/instances/my-instance/restart \
  -H "X-Api-Key: my-admin-key"
```

## How It Works

```
1. Instance created with historySync: true
2. Device pairs -> WhatsApp sends history sync data
3. WSAPI intercepts sync events:
   a. Upserts chats into ChatStore (always happens, even without historySync)
   b. Projects messages and caches them in wsapi_history_sync_messages table
4. RECENT sync completes 
   -> WSAPI publishes initial_sync_finished event
5. Consumer receives initial_sync_finished
   -> Calls POST /session/flush-history
6. WSAPI reads cached messages, groups by chat, publishes as
   message_history_sync events (chunked at 500 messages per event)
7. Cache is cleared after flush
```

## Events

### `initial_sync_finished`

Published **once** after the initial history sync completes (RECENT sync progress >= 100%). Only emitted when `historySync` is enabled. This event signals that the cache is fully populated and ready to be flushed.

```json
{
  "eventId": "evt_1709472000000_a1b2c3d4e5f6g7h8",
  "instanceId": "my-instance",
  "eventType": "initial_sync_finished",
  "receivedAt": "2026-02-18T12:00:00Z",
  "eventData": {}
}
```

### `message_history_sync`

Published when history sync messages are flushed (via API) or received on-demand. Messages are grouped by chat, with a maximum of 500 messages per event.

```json
{
  "eventId": "evt_1709472000000_a1b2c3d4e5f6g7h8",
  "instanceId": "my-instance",
  "eventType": "message_history_sync",
  "receivedAt": "2026-02-18T12:00:00Z",
  "eventData": {
    "chatId": "1234567890@s.whatsapp.net",
    "messages": [
      {
        "id": "ABCDEF1234567890",
        "chatId": "1234567890@s.whatsapp.net",
        "sender": {
          "id": "1234567890@s.whatsapp.net",
          "isMe": false
        },
        "isGroup": false,
        "time": "2026-02-18T11:30:00Z",
        "type": "text",
        "text": "Hello!"
      }
    ]
  }
}
```

## API Usage

### Flush cached history

After receiving the `initial_sync_finished` event, call this endpoint to publish the cached messages as `message_history_sync` events:

```bash
curl -X POST http://localhost:8080/session/flush-history \
  -H "X-Instance-Id: my-instance" \
  -H "X-Api-Key: my-secret-key"
```

The endpoint returns `202 Accepted` immediately. Messages are published asynchronously — your webhook or Redis stream will receive `message_history_sync` events grouped by chat.

If you change the instance configuration while a flush is running, the remaining events use the new webhook URL, signing secret and `publishEvents`. The cache is still cleared at the end, so wait for the flush to finish before disabling publishing or removing the webhook.

### Request on-demand history for a specific chat

You can also request history for a specific chat at any time (the device must be paired):

```bash
curl -X POST http://localhost:8080/chats/1234567890@s.whatsapp.net/messages \
  -H "X-Instance-Id: my-instance" \
  -H "X-Api-Key: my-secret-key" \
  -H "Content-Type: application/json" \
  -d '{"lastMessageId":"ABCDEF1234567890","lastMessageSenderId":"1234567890@s.whatsapp.net","lastMessageTimestamp":"2026-02-18T11:30:00Z","count":50}'
```

The body names an anchor: the oldest message you already have in that chat (its ID, sender and timestamp). The phone returns up to `count` messages (default 50, max 500) sent **before** the anchor.

`lastMessageTimestamp` is optional but recommended. It is an RFC 3339 timestamp, such as the `time` field of the message. The phone looks the anchor up by its ID and falls back to the timestamp when it does not know that ID; without a timestamp, it does not answer in that case.

This triggers an on-demand history sync from WhatsApp, which produces `message_history_sync` events directly (without caching).

To page further back, use the oldest message of each answer as the next anchor. An answer can have fewer messages than `count` and still not be the last one. When the chat has nothing older, the event arrives with an empty array, so stop requesting:

```json
"eventData": {
  "chatId": "1234567890@s.whatsapp.net",
  "messages": []
}
```

The empty array is also sent when the phone reports older messages that it has no access to: requesting again would not bring them.

No event does not mean the end of the history. The phone may be offline, or may have sent only messages that cannot be converted to message events. It may also have sent no messages while reporting that it still has older ones; WSAPI then logs `empty on-demand history answer not published: the phone has older messages`, and you can send the same request again later.

## Cache Details

- Cached messages are stored in the `wsapi_history_sync_messages` table in the whatsmeow database
- Cache entries have a **24-hour TTL**, counted from when each chunk is cached — expired rows are lazily cleaned up
- The cache is cleared after a successful flush
- Messages are deduplicated by ID during flush
- The `initial_sync_finished` event fires once per pairing (resets on each new `PairSuccess`)

## Processing and Memory

WhatsApp delivers history in chunks. Each instance downloads, stores and processes its chunks **one at a time, in arrival order**, and the rest wait in an in-memory queue that holds only the notifications, not the data. A process-wide limit caps how many chunks are in flight across all instances:

```bash
WSAPI_HISTORY_SYNC_CONCURRENCY=1   # default; 0 = unlimited
```

- Live messages are not held up by a sync in progress.
- On-demand requests go through the same queue and limit, so their `message_history_sync` event arrives after the instance's chunks already waiting, and after its turn if other instances are syncing.
- With the default limit, instances that pair at the same time take turns, so `initial_sync_finished` can arrive later for some of them.
- Chunks still queued when an instance is restarted, logged out or deleted, or when the server stops, are dropped. Wait for `initial_sync_finished` before restarting an instance that has just been paired.
- Each chunk has 10 minutes to download and store. If the download runs out of time, the chunk is logged as `history sync chunk download failed` and skipped, so it cannot hold up the other instances. If the last chunk of the initial sync is skipped, `initial_sync_finished` is not published; the messages cached so far can still be flushed.
- If the 10 minutes run out while the chunk is being stored, it is logged as `history sync chunk storage timed out`. Its messages are still processed as usual, but the encryption secrets of those messages are not saved, so later poll votes, encrypted edits and similar updates to them cannot be decrypted. Other data of that chunk, such as phone number to LID mappings, may be missing too.

Every processed chunk logs `history sync chunk processed` with its type, order, progress, compressed size, queue length, timings and heap size.

## Typical Consumer Flow

```
1. Create instance with historySync: true
2. Pair device (QR or pair code)
3. Wait for logged_in event
4. Wait for initial_sync_finished event
5. POST /session/flush-history
6. Process message_history_sync events from webhook/Redis
7. Instance is ready for real-time events
```
