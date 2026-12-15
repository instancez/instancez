---
title: Realtime Chat
description: Live messages, typing indicators and who's online with unmodified supabase-js.
---

Chat rooms where new messages stream in through `postgres_changes`, typing goes over broadcast, and presence shows who is online. Everything runs on private channels guarded by `realtime.policies`. Start it with `inz init --template realtime-chat`.

## instancez.yaml

```yaml
version: 1
tables:
  rooms:
    rls_enabled: true
    fields:
      - { name: id, type: uuid, primary_key: true, default: uuid_v7() }
      - { name: name, type: text, required: true }
      - { name: created_by, type: uuid, required: true, default: auth.uid(), foreign_key: { references: auth.users.id, on_delete: cascade } }
    rls:
      - operations: [select]
        using: "auth.is_authenticated()"
      - operations: [insert]
        with_check: "created_by = auth.uid()"
  messages:
    rls_enabled: true
    realtime: true
    fields:
      - { name: id, type: bigserial, primary_key: true }
      - { name: room_id, type: uuid, required: true, foreign_key: { references: rooms.id, on_delete: cascade } }
      - { name: author_id, type: uuid, required: true, default: auth.uid(), foreign_key: { references: auth.users.id, on_delete: cascade } }
      - { name: body, type: text, required: true }
      - { name: created_at, type: timestamptz, required: true, default: now() }
    rls:
      - operations: [select]
        using: "auth.is_authenticated()"
      - operations: [insert]
        with_check: "author_id = auth.uid()"
      - operations: [delete]
        using: "author_id = auth.uid()"
rpc:
  announce:
    auth_required: true
    language: sql
    args:
      - { name: p_room, type: uuid, required: true }
      - { name: p_text, type: text, required: true }
    returns: { type: void }
    body: "SELECT realtime.send(jsonb_build_object('text', p_text), 'announcement', 'room:' || p_room::text, true)"
realtime:
  policies:
    - operations: [select]
      extensions: [broadcast, presence]
      using: "realtime.topic() like 'room:%' and auth.is_authenticated()"
    - operations: [insert]
      extensions: [broadcast, presence]
      with_check: "realtime.topic() like 'room:%' and auth.is_authenticated()"
```

## Client

```js
import { createClient } from '@supabase/supabase-js'

const supabase = createClient('http://localhost:8080', 'inz_publishable_...')
await supabase.auth.signInWithPassword({ email, password })
const { data: { user } } = await supabase.auth.getUser()

const { data: room } = await supabase.from('rooms').insert({ name: 'general' }).select().single()

const channel = supabase
  .channel(`room:${room.id}`, { config: { private: true, presence: { key: user.id } } })
  .on('postgres_changes',
    { event: 'INSERT', schema: 'public', table: 'messages', filter: `room_id=eq.${room.id}` },
    ({ new: msg }) => console.log('message', msg.body))
  .on('broadcast', { event: 'typing' }, ({ payload }) => console.log('typing', payload.user))
  .on('broadcast', { event: 'announcement' }, ({ payload }) => console.log('banner', payload.text))
  .on('presence', { event: 'sync' }, () => console.log('online', Object.keys(channel.presenceState())))
  .subscribe(async (status) => {
    if (status === 'SUBSCRIBED') await channel.track({ name: user.email })
  })

await supabase.from('messages').insert({ room_id: room.id, body: 'hi' })
await channel.send({ type: 'broadcast', event: 'typing', payload: { user: user.id } })
await supabase.rpc('announce', { p_room: room.id, p_text: 'welcome' })
```

`announce` persists its message, so a client that joins later can fetch the recent ones:

```js
supabase.channel(`room:${room.id}`, {
  config: { private: true, broadcast: { replay: { since: Date.now() - 60_000, limit: 25 } } },
}).on('broadcast', { event: 'announcement' }, ({ payload, meta }) => console.log(payload.text, meta.replayed))
  .subscribe()
```

## Notes

- `supabase.channel()` returns the existing channel when one with the same topic is open. Call `removeChannel` first if you need different options.
- DELETE events on RLS tables carry only the primary key, so a filter on another column never matches them. Subscribe to DELETE without a filter.
- Broadcast skips the sender. Set `config: { broadcast: { self: true } }` to receive your own messages.
- An anonymous client cannot join `room:` channels, and RLS keeps message rows away from it.
