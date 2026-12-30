---
title: Realtime
description: Live database changes, broadcast messages and presence over WebSocket, with the unmodified supabase-js client.
---

Realtime works with `supabase.channel()` and needs no extra service. `inz serve` and `inz dev` run a WebSocket gateway in the same process at `/realtime/v1/websocket`.

Three features share one channel API:

- **Postgres changes**: INSERT, UPDATE and DELETE events for tables you mark `realtime`.
- **Broadcast**: messages between clients, from the server over REST, or from SQL. Messages can be stored and replayed.
- **Presence**: who is online, with a small piece of state per client.

> **How this differs from Supabase:** Supabase reads the Postgres write-ahead log, so every committed write emits an event, wherever it came from. instancez captures changes inside `inz serve` and `inz dev`, so only writes made through them emit events: the REST API, `rpc` and code functions. Writes from `psql`, migrations, cron jobs or another service connected straight to the database emit nothing. To get events for those, send the write through the REST API or an `rpc`. See [What is captured](#what-is-captured).

The [realtime-chat template](https://github.com/instancez/instancez/tree/main/pkg/templates/catalog/realtime-chat) uses all three. Start it with `inz init --template realtime-chat`. In the template, every signed-in user can see and join every room.

## Postgres changes

Turn it on per table:

```yaml
tables:
  messages:
    rls_enabled: true
    realtime: true
    fields:
      - { name: id, type: bigserial, primary_key: true }
      - { name: room_id, type: uuid, required: true }
      - { name: body, type: text, required: true }
    rls:
      - operations: [select]
        using: "auth.is_authenticated()"
```

Subscribe with supabase-js:

```js
supabase
  .channel('room-1')
  .on(
    'postgres_changes',
    { event: 'INSERT', schema: 'public', table: 'messages', filter: `room_id=eq.${roomId}` },
    (payload) => console.log(payload.new),
  )
  .subscribe()
```

Each event is checked against the subscriber's RLS policies, so a client only receives rows it could `select`. Keep `rls_enabled: true` on every realtime table. `inz vet` flags a realtime table with RLS off, because every client would receive every row.

### Old values

An UPDATE event carries `old` with only the primary key by default. To send the full old row, set `old: full`:

```yaml
tables:
  orders:
    rls_enabled: true
    realtime:
      old: full
```

DELETE events on tables with RLS always carry only the primary key in `old`, even with `old: full`. The row is gone, so instancez cannot check the policy against it.

### Filters

`filter` takes one or more conditions joined by `,` (AND). Each has the form `column=op.value`, with `not.` allowed before the operator.

| Operator | Meaning |
|----------|---------|
| `eq`, `neq` | Equal, not equal |
| `lt`, `lte`, `gt`, `gte` | Comparison |
| `in` | One of a list: `status=in.(open,paid)` |
| `like`, `ilike` | Pattern with `%` and `_`, case sensitive or not |
| `match`, `imatch` | Regular expression, case sensitive or not |
| `is` | `null`, `not_null`, `true`, `false`, `unknown` |
| `isdistinct` | Not equal, treating NULL as a value |

Details that differ from Postgres:

- Filters run in instancez, not in Postgres. Text ordering (`lt`, `gt`) compares bytes, like the C collation.
- `match` and `imatch` use Go RE2 syntax. Backreferences and lookarounds are rejected at join.
- A DELETE filter only sees the columns that `old` carries, which is the primary key unless `old: full`. On tables with RLS it only ever sees the primary key.
- On `json`, `jsonb` and array columns only `eq`, `neq` and `is` are accepted. `lt`, `lte`, `gt`, `gte`, `in` and `isdistinct` are rejected at join.
- A filter string is capped at 8192 bytes.
- Timestamp values (`timestamp`, `timestamptz`, `date` columns) accept RFC 3339, the same with a space instead of `T`, a bare `YYYY-MM-DD`, with or without fractional seconds and a zone, plus `infinity` and `-infinity`.
- An UPDATE is matched on the new row. A row that moves out of a filter emits nothing.

### Tables without a primary key

A table without a primary key still emits events, but INSERT and UPDATE carry only `schema`, `table`, `type` and `errors: ["Error 400: Bad Request, no primary key"]`, with no row data. Give realtime tables a primary key. `inz vet` warns with `realtime-no-pk`.

### Too many changes

A transaction with more than `realtime.limits.max_changes_per_tx` changes (default 1000) sends no row events. Subscribers get one `system` message instead. Refetch when you see it:

```js
channel.on('system', {}, (msg) => {
  if (msg.extension === 'postgres_changes' && msg.status === 'error' && msg.message.startsWith('TooManyChanges')) {
    refetch()
  }
})
```

### What is captured

Only writes made through `inz serve` or `inz dev` emit events: the REST API, `rpc`, code functions and `realtime.send` from SQL they run. An `rpc` call is captured only when some table has `realtime` on or the rpc body contains `realtime.`. An rpc that reaches `realtime.send` only through another function or a trigger, with no realtime table, stores the message but does not push it. A `GET` rpc is never captured. Writes that skip it, such as `psql` or another tool connected to the database, emit nothing. TRUNCATE emits nothing.

Events from one transaction arrive in write order, with one exception: broadcasts sent with `realtime.send` are delivered before the transaction's table changes, whatever order they were written in. Transactions whose first change is on the same table arrive in commit-enqueue order, and so do broadcast-only transactions to the same first topic (see Dispatch). A transaction that touches several tables or topics is ordered only by its first one, so its later changes can interleave with other transactions. A broadcast-only transaction can overtake an earlier table change on another shard. Otherwise there is no order.

### Dispatch

By default `inz serve` delivers changes after the HTTP response, so a write does not wait for subscribers. Jobs are sharded across up to 4 workers by the first change in the transaction: its table, or its first topic for a broadcast-only transaction. Jobs with the same first key are delivered in the order they were enqueued. REST `/api/broadcast` skips the queue and sends immediately, so it can overtake changes still queued.

- **Full queue:** a write waits up to `INSTANCEZ_REALTIME_DISPATCH_TIMEOUT` for room, then its changes are dropped and `instancez_realtime_dispatch_dropped_total` counts it. A warning logs at most once a minute.
- **Memory:** at most `INSTANCEZ_REALTIME_DISPATCH_QUEUE` x `max_changes_per_tx` captured rows wait in memory.
- **Shutdown:** queued deliveries drain before the process exits, within the shutdown deadline. A write that arrives after the queue closes is delivered inline, so it can reach subscribers before older queued changes to the same table.
- **Lambda:** dispatch is synchronous, because the process freezes after the response. Set `INSTANCEZ_REALTIME_DISPATCH_MODE=sync` anywhere else to get the same.

A table with `realtime` on adds a row-level UPDATE trigger. Expect about 10 to 12 percent extra time on very large bulk updates. Tables without `realtime` pay nothing.

## Broadcast

Broadcast sends a message to every client on a topic. Use it for typing indicators, cursors and notifications.

```js
const channel = supabase.channel('room:1', { config: { broadcast: { self: false, ack: true } } })

channel.on('broadcast', { event: 'typing' }, ({ payload }) => console.log(payload.user))
await channel.subscribe()
await channel.send({ type: 'broadcast', event: 'typing', payload: { user: 'ada' } })
```

- `self: true` sends the message back to the sender too. The default is `false`.
- `ack: true` makes `send` wait for the server to accept the message.
- Binary payloads work with realtime-js on the WebSocket and with `Content-Type: application/octet-stream` over REST.

### Public and private channels

Channels are public by default: any client with the publishable key can join, send and receive. For access control, join with `private: true`:

```js
supabase.channel('room:1', { config: { private: true } })
```

A private channel is checked against `realtime.policies` at join and again when the token refreshes. With no policy, private joins are denied. Set `public_channels: false` to refuse public channels entirely.

```yaml
realtime:
  public_channels: true
  policies:
    - operations: [select]
      extensions: [broadcast, presence]
      using: "realtime.topic() like 'room:%' and auth.is_authenticated()"
    - operations: [insert]
      extensions: [broadcast, presence]
      with_check: "realtime.topic() like 'room:%' and auth.is_authenticated()"
```

- `select` lets a client receive. `insert` lets it send or track.
- `extensions` is a list of `broadcast`, `presence` and `persistence`. It defaults to `broadcast` and `presence`.
- `persistence` is only valid on `insert`. It allows messages to be stored (see below).
- Policies use `using` for `select` and `with_check` for `insert`, like table `rls:`. `realtime.topic()` is the channel name without the `realtime:` prefix.
- Policies are plain RLS expressions, so `auth.uid()`, `auth.jwt()` and joins to your own tables work.

When a join is refused for good, such as a policy denial or `public_channels: false`, the server sends the error and then `phx_close`, so the client stops retrying. Transient errors, such as an expired token at join, are retryable and supabase-js retries with the refreshed token.

A client that passes the publishable key as its `access_token` is treated as `anon`. It is not an error.

### Storing and replaying messages

Stored messages live in `realtime.messages` in daily partitions. A message sent with `persist` expires after its ttl (72 hours at most) and is never replayed after that. A partition is dropped once it is entirely older than 72 hours, so rows can stay up to about a day longer. Messages from `realtime.send` have no ttl and replay until their partition is dropped. A private channel can replay them on join:

```js
supabase.channel('room:1', {
  config: { private: true, broadcast: { replay: { since: Date.now() - 3600_000, limit: 50 } } },
})
```

`since` is Unix milliseconds. `limit` is clamped to 1 to 100 and defaults to 25. Replay needs `select` permission for `broadcast`. Public channels cannot replay. Replayed messages arrive after the join reply and before live traffic, with `meta.replayed: true`.

A message is stored when it is sent with `persist` on a private channel and the sender has an `insert` policy with the `persistence` extension. Without that permission it is still delivered, just not stored. The ttl is 1 to 259200 seconds (72 hours), the default.

### REST

Servers and clients that have not joined can send over HTTP. Both routes need the `apikey` header and accept an optional `Authorization: Bearer <token>`. Success is `202` with an empty body.

```sh
# One message to one topic, optionally stored
curl -X POST "$URL/realtime/v1/api/broadcast/room%3A1/events/note?private=true&persist=true" \
  -H "apikey: $KEY" -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{"text":"hello"}'

# A batch
curl -X POST "$URL/realtime/v1/api/broadcast" -H "apikey: $KEY" -H 'Content-Type: application/json' \
  -d '{"messages":[{"topic":"room:1","event":"note","payload":{"text":"hello"},"private":false}]}'
```

Use `persist[ttl]=600` for a custom ttl. The batch route does not store messages.

Errors: `401` bad key or token, `403` private message denied on the single route or a public message when `public_channels: false`, `422` bad shape or `Payload size exceeds tenant limit`, `429` rate limit. A private message that the sender may not write is dropped on the batch route, which still answers `202`.

### From SQL

Call these from `rpc` bodies and migrated SQL:

```sql
SELECT realtime.send(jsonb_build_object('text', 'hi'), 'note', 'room:1', true);
SELECT realtime.send_binary('\xdeadbeef'::bytea, 'blob', 'room:1', true);
```

`realtime.broadcast_changes(topic_name, event_name, operation, table_name, table_schema, new, old, level default 'ROW')` is available for row triggers that publish changes as broadcast messages.

`realtime.send` stores the message and delivers it when the surrounding transaction commits. A policy denial is swallowed with a warning, so the call never fails because of it. Every other error, including an empty topic or an event outside 1 to 255 bytes, fails the call. A message sent from a transaction that rolls back is never stored or delivered. Outside `inz serve`, the message is stored but not pushed live.

## Presence

Presence shares small pieces of state, such as who is online.

```js
const channel = supabase.channel('room:1', { config: { presence: { key: user.id } } })

channel
  .on('presence', { event: 'sync' }, () => console.log(channel.presenceState()))
  .subscribe(async (status) => {
    if (status === 'SUBSCRIBED') await channel.track({ name: 'Ada', status: 'online' })
  })
```

- **Key.** `presence.key` groups a user's devices. When it is empty, the server picks a random one per connection. The key may be at most 1024 bytes.
- **Devices.** Two sockets with the same key give one key with two entries in `presenceState()`. When one leaves, the other stays.
- **Tracking.** Call `track` again to replace the state. `untrack` removes it.
- **Private channels.** Receiving presence needs `select` with the `presence` extension. Tracking needs `insert` with it.
- **Limits.** A channel allows 5 `track` or `untrack` calls per 30 seconds. The sixth closes the channel with a `Client presence rate limit exceeded` system error. A tracked payload larger than `max_payload` closes it with `Track message size exceeded`.

Presence entries are removed:

| Event | Leave is sent |
|-------|---------------|
| Client closes cleanly | Immediately |
| Client vanishes (network loss) | Within 60 seconds, the heartbeat timeout |
| Gateway crashes | In up to 45 seconds, when its lease expires (`INSTANCEZ_REALTIME_LEASE_TTL` plus one sweep) |
| Gateway drains on SIGTERM | Immediately |
| Token expires | Immediately, the channel is closed |

## Limits and caps

Set limits under `realtime.limits`, all optional (see [config](/api-reference/config/#realtime)).

| Limit | Default | When exceeded |
|-------|---------|---------------|
| `max_connections` | 200 | New upgrades get `429 Too many connected users`. |
| `channels_per_connection` | 100 | The join fails with `ChannelRateLimitReached: Too many channels`. |
| `messages_per_second` | 100 | REST broadcast gets `429`. Not applied to WebSocket sends. |
| `max_payload` | `3000KB` | WebSocket: an `ack` reply with `payload_size_exceeded`, otherwise dropped. REST: `422`. |
| `max_changes_per_tx` | 1000 | One `TooManyChanges` system message instead of row events. |

Fixed limits:

- Each socket may send 100 broadcasts per second, with a burst of 1000. Extra frames wait their turn. With more than 2000 frames queued, the socket is closed.
- Replay returns at most 100 messages.

Operators can set ceilings for the whole deployment with `INSTANCEZ_REALTIME_CAP_MAX_CONNECTIONS`, `..._MESSAGES_PER_SECOND`, `..._MAX_PAYLOAD` and `..._CHANNELS_PER_CONNECTION`. A limit set in the YAML applies up to the cap. A limit the YAML leaves out takes the cap, or the default above when there is no cap. See [Environment variables](/deploy/env-vars/#realtime-serve).

## Deploying with a gateway

On one machine you configure nothing. Move to a separate gateway when serve cannot hold sockets (Lambda, Cloud Run with scale to zero) or when you want to scale sockets apart from the API.

| Setup | Gateway | What to set |
|-------|---------|-------------|
| One `inz serve` | In process | Nothing. |
| Several `inz serve` replicas | In process, one per replica | The same `INSTANCEZ_REALTIME_GATEWAY_SECRET` on every replica. Set `INSTANCEZ_REALTIME_ADVERTISE_URL` if replicas cannot reach each other on their detected address. |
| Separate gateway | `inz gateway` | On the gateway: `INSTANCEZ_GATEWAY_UPSTREAM` and `INSTANCEZ_GATEWAY_MASTER_SECRET`. On serve: `INSTANCEZ_REALTIME_GATEWAY_URL` and `INSTANCEZ_REALTIME_GATEWAY_SECRET`. |

Serve state lives in Postgres, so any number of serve replicas works.

For a separate gateway:

```sh
INSTANCEZ_GATEWAY_MASTER_SECRET=<master> inz gateway secret --host api.example.com
```

Set that output as `INSTANCEZ_REALTIME_GATEWAY_SECRET` on serve. Variables for both sides are in [Environment variables](/deploy/env-vars/#realtime-gateway).

Route `/realtime/v1/websocket` on your public host to the gateway and everything else to serve. The gateway answers `/live` and `/ready`, and `/metrics` with the master secret as a bearer token. On SIGTERM it returns 503 on `/ready` and closes sockets gradually over `INSTANCEZ_GATEWAY_DRAIN_SECONDS`. Give pods a termination grace period longer than that.

Fast-path broadcasts stay inside the gateway. Joins, presence and stored messages call serve. `inz doctor` reports a missing secret when several in-process gateways are live. See [Kubernetes](/deploy/kubernetes/#realtime-gateway) for the Helm chart.

## Postgres requirements

`realtime.gateways`, `realtime.subscriptions`, `realtime.bindings` and `realtime.presence` are UNLOGGED tables. `realtime.binding_gen` and `realtime.messages` are logged. There is no version floor beyond the documented Postgres 14 (`ALTER TABLE ... SET UNLOGGED` exists since 9.5).

UNLOGGED tables are not written to the WAL, so they are not replicated:

- They cannot be read on a hot standby, and logical replication skips them. Point serve at the primary.
- They come back empty after a crash, an HA failover or promotion, a Neon compute restart (including scale to zero), a Cloud SQL HA failover and a backup restore.
- After that, clients rejoin through lease reconciliation, within one lease renew (`INSTANCEZ_REALTIME_LEASE_TTL` divided by 3).
- CockroachDB ignores UNLOGGED and keeps the tables durable. That works, without the WAL saving.
- `pg_dump --no-unlogged-table-data` skips their rows. Nothing in them needs a backup.

## Troubleshooting

- **A Node.js client never reconnects after an outage.** On some Node 22 releases (seen on 22.23.5), the built-in `WebSocket` reports `error` but never `close` when the upgrade fails, so supabase-js never schedules a reconnect. Upgrade to Node 22.24 or later.

## Non-goals

- No CRDT presence across regions and no presence history.
- API Gateway WebSockets cannot host the gateway, because they cannot echo Phoenix heartbeats.

See [Supabase SDK compatibility](/supabase-compatibility/#realtime) for where behavior differs from Supabase Realtime.
