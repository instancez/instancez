// Usage: node gen_vectors.mjs [path/to/realtime-js/dist/main/lib/serializer.js] > vectors.json
import { pathToFileURL } from 'node:url'
import { resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const defaultPath = fileURLToPath(new URL('../../../../test/integration/supabase-js/node_modules/@supabase/realtime-js/dist/main/lib/serializer.js', import.meta.url))
const mod = await import(pathToFileURL(resolve(process.argv[2] ?? defaultPath)).href)
const Serializer = mod.default?.default ?? mod.default
const s = new Serializer()

const raw = new Uint8Array([0, 1, 2, 255]).buffer
const cases = [
  { name: 'json', topic: 'realtime:room', event: 'greet', payload: { a: 1 }, extra: {} },
  { name: 'raw', topic: 'realtime:room', event: 'blob', payload: raw, extra: {} },
  { name: 'empty', topic: 'realtime:room', event: 'ping', payload: new ArrayBuffer(0), extra: {} },
  { name: 'persist_true', topic: 'realtime:room', event: 'p', payload: { x: 1 }, extra: { persist: true } },
  { name: 'persist_ttl', topic: 'realtime:room', event: 'p', payload: { x: 1 }, extra: { persist: { ttl: 60 } } },
  { name: 'unicode_topic', topic: 'realtime:café☕', event: 'e', payload: { ok: true }, extra: {} },
  { name: 'unicode_event', topic: 'realtime:room', event: '😀', payload: { ok: true }, extra: {} },
]

const out = cases.map((c) => {
  const msg = {
    join_ref: '1',
    ref: '2',
    topic: c.topic,
    event: 'broadcast',
    payload: { type: 'broadcast', event: c.event, payload: c.payload, ...c.extra },
  }
  let hex
  s.encode(msg, (buf) => {
    hex = Buffer.from(buf).toString('hex')
  })
  const isRaw = c.payload instanceof ArrayBuffer
  return {
    name: c.name,
    join_ref: '1',
    ref: '2',
    topic: c.topic,
    user_event: c.event,
    json: !isRaw,
    meta: Object.keys(c.extra).length ? JSON.stringify(c.extra) : '',
    payload_hex: isRaw
      ? Buffer.from(c.payload).toString('hex')
      : Buffer.from(JSON.stringify(c.payload)).toString('hex'),
    frame_hex: hex,
  }
})
console.log(JSON.stringify(out, null, 2))
