---
title: Realtime
description: Live database changes, broadcast messages and presence over WebSocket, with the unmodified supabase-js client.
---

Realtime works with `supabase.channel()` and needs no extra service. `inz serve` and `inz dev` run a WebSocket gateway in the same process at `/realtime/v1/websocket`.

Three features share one channel API:

- **Postgres changes**: INSERT, UPDATE and DELETE events for tables you mark `realtime`.
- **Broadcast**: messages between clients, from the server over REST, or from SQL. Messages can be stored and replayed.
- **Presence**: who is online, with a small piece of state per client.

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

Only writes made through `inz serve` or `inz dev` emit events: the REST API, `rpc`, code functions and `realtime.send` from SQL they run. Writes that skip it, such as `psql` or another tool connected to the database, emit nothing. TRUNCATE emits nothing.

Events from separate transactions are not guaranteed to arrive in commit order. Events from one transaction arrive in write order.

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

Stored messages live in `realtime.messages` for 72 hours, in daily partitions that are dropped whole. A private channel can replay them on join:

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

`realtime.broadcast_changes(topic, event, operation, table, schema, new, old)` is available for row triggers that publish changes as broadcast messages.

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
| Gateway crashes | Within about 80 seconds, when its lease expires |
| Gateway drains on SIGTERM | Immediately |
| Token expires | Immediately, the channel is closed |

## Limits and caps

Set limits under `realtime.limits`. All keys are optional.

```yaml
realtime:
  limits:
    messages_per_second: 100
    max_payload: 3000KB
    channels_per_connection: 100
    max_connections: 200
    max_changes_per_tx: 1000
```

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
- Stored messages are kept for 72 hours.

Operators can lower these for the whole deployment with `INSTANCEZ_REALTIME_CAP_MAX_CONNECTIONS`, `..._MESSAGES_PER_SECOND`, `..._MAX_PAYLOAD` and `..._CHANNELS_PER_CONNECTION`. The effective limit is the smaller of the YAML value and the cap. See [Environment variables](/deploy/env-vars/#realtime-serve).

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
# Print the secret serve needs for your host
INSTANCEZ_GATEWAY_MASTER_SECRET=<master> inz gateway secret --host api.example.com

# Gateway
INSTANCEZ_GATEWAY_UPSTREAM=http://serve:8080 \
INSTANCEZ_GATEWAY_MASTER_SECRET=<master> \
INSTANCEZ_GATEWAY_SINGLE_HOST=api.example.com \
inz gateway

# Serve
INSTANCEZ_REALTIME_GATEWAY_URL=https://api.example.com \
INSTANCEZ_REALTIME_GATEWAY_SECRET=<printed secret> \
inz serve
```

Route `/realtime/v1/websocket` on your public host to the gateway and everything else to serve. The gateway answers `/live` and `/ready`, and `/metrics` with the master secret as a bearer token. On SIGTERM it returns 503 on `/ready` and closes sockets gradually over `INSTANCEZ_GATEWAY_DRAIN_SECONDS`. Give pods a termination grace period longer than that.

Fast-path broadcasts stay inside the gateway. Joins, presence and stored messages call serve. `inz doctor` reports a missing secret when several in-process gateways are live. See [Kubernetes](/deploy/kubernetes/#realtime-gateway) for the Helm chart.

## Non-goals

- Writes that bypass `inz serve` do not emit events.
- No CRDT presence across regions and no presence history.
- No custom SDK or transport. Clients use supabase-js and WebSocket.
- API Gateway WebSockets cannot host the gateway, because they cannot echo Phoenix heartbeats.

See [Supabase SDK compatibility](/supabase-compatibility/#realtime) for where behavior differs from Supabase Realtime.
