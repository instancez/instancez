// supabase-js realtime compatibility harness. Exits non-zero on any failed step.
// Env: INSTANCEZ_URL, INSTANCEZ_PUBLISHABLE_KEY, INSTANCEZ_SECRET_KEY, RT_MODE (inprocess|gateway|disabled), RT_ONLY (comma list of step prefixes).
import { createClient } from '@supabase/supabase-js'
import { RealtimeClient } from '@supabase/realtime-js'
import http from 'node:http'
import { deepStrictEqual as deepEqual } from 'node:assert/strict'

const URL = process.env.INSTANCEZ_URL
const PUBLISHABLE_KEY = process.env.INSTANCEZ_PUBLISHABLE_KEY
const MODE = process.env.RT_MODE || 'inprocess'
const ONLY = (process.env.RT_ONLY || '').split(',').filter(Boolean)
if (!URL || !PUBLISHABLE_KEY) {
  console.error('INSTANCEZ_URL and INSTANCEZ_PUBLISHABLE_KEY must be set')
  process.exit(2)
}

let failures = 0
const step = async (name, fn) => {
  if (ONLY.length && !ONLY.some((p) => name.startsWith(p))) return
  try {
    await fn()
    console.log(`  ok  ${name}`)
  } catch (err) {
    failures++
    console.error(`  FAIL ${name}`)
    console.error(err?.stack || err)
  }
}
const assert = (cond, msg) => {
  if (!cond) throw new Error(msg || 'assertion failed')
}
const assertEq = (got, want, msg) => {
  if (got !== want) throw new Error(`${msg || 'assertEq'}: got ${JSON.stringify(got)}, want ${JSON.stringify(want)}`)
}

const waitFor = async (pred, what, ms = 15000) => {
  const end = Date.now() + ms
  for (;;) {
    const v = await pred()
    if (v) return v
    if (Date.now() > end) throw new Error(`timed out waiting for ${typeof what === 'function' ? what() : what}`)
    await new Promise((r) => setTimeout(r, 25))
  }
}

const wsEndpoint = `${URL.replace(/^http/, 'ws')}/realtime/v1`
const clients = []
const track = (c) => (clients.push(c), c)
const newClient = (opts = {}, key = PUBLISHABLE_KEY) =>
  track(createClient(URL, key, { auth: { persistSession: false, autoRefreshToken: false }, ...opts }))
const rawClient = (opts = {}) => track({ realtime: new RealtimeClient(wsEndpoint, opts) })
const closeAll = async () => {
  for (const c of clients.splice(0)) {
    await c.realtime.removeAllChannels().catch(() => {})
  }
}

// join records every status and system message a channel sees.
const join = (client, name, config = {}, timeout) => {
  const ch = client.channel(name, { config })
  const seen = { statuses: [], errors: [], system: [], ch }
  ch.on('system', {}, (p) => seen.system.push(p))
  ch.subscribe((status, err) => {
    seen.statuses.push(status)
    if (err) seen.errors.push(err.message)
  }, timeout)
  seen.has = (s) => seen.statuses.includes(s)
  seen.waitFor = (s, ms) => waitFor(() => seen.has(s), () => `status ${s} (saw ${seen.statuses})`, ms)
  return seen
}

const mint = async (sub, ttl) => {
  const r = await fetch(`${URL}/__test/mint?sub=${sub}&ttl=${ttl}`)
  assert(r.ok, `mint failed ${r.status}`)
  return r.text()
}

const upgrade = (path) =>
  new Promise((resolve, reject) => {
    const u = new globalThis.URL(`${URL}${path}`)
    const req = http.request(u, {
      headers: { Connection: 'Upgrade', Upgrade: 'websocket', 'Sec-WebSocket-Version': '13', 'Sec-WebSocket-Key': 'dGhlIHNhbXBsZSBub25jZQ==' },
    })
    req.on('response', (res) => {
      let body = ''
      res.on('data', (d) => (body += d))
      res.on('end', () => resolve({ status: res.statusCode, body }))
    })
    req.on('upgrade', (res, socket) => {
      socket.destroy()
      resolve({ status: res.statusCode, body: '' })
    })
    req.on('error', reject)
    req.end()
  })

const email = `rt_${Date.now()}_${Math.floor(Math.random() * 1e6)}@example.com`
const password = 'hunter2hunter2'

const signedIn = async () => {
  const sb = newClient()
  const { data, error } = await sb.auth.signInWithPassword({ email, password })
  assert(!error, `signIn: ${error?.message}`)
  await waitFor(() => sb.realtime.accessTokenValue === data.session.access_token, 'realtime token = session token')
  return { sb, session: data.session }
}

if (MODE === 'disabled') {
  await step('disabled: subscribe ends CHANNEL_ERROR or TIMED_OUT and REST works', async () => {
    const sb = newClient()
    const seen = join(sb, 'off', {}, 2000)
    await waitFor(() => seen.has('CHANNEL_ERROR') || seen.has('TIMED_OUT'), 'failure status', 10000)
    assert(!seen.has('SUBSCRIBED'), 'must not subscribe when realtime is disabled')
    const { error } = await sb.from('rt_items').select('*').limit(1)
    assert(!error, `REST: ${error?.message}`)
    await closeAll()
  })
  process.exit(failures ? 1 : 0)
}

{
  const sb = newClient()
  const { error } = await sb.auth.signUp({ email, password })
  if (error) throw new Error(`signUp: ${error.message}`)
}

await step('connect with publishable key', async () => {
  const seen = join(newClient(), 'public-a')
  await seen.waitFor('SUBSCRIBED')
  await closeAll()
})

await step('connect without apikey rejected', async () => {
  const r = await upgrade('/realtime/v1/websocket?vsn=2.0.0')
  assertEq(r.status, 401)
  assert(r.body.includes('API key is missing'), r.body)
  let threw = false
  try {
    rawClient({ params: {} })
  } catch {
    threw = true
  }
  assert(threw, 'client without apikey must refuse to construct')
})

await step('connect with wrong apikey rejected', async () => {
  const r = await upgrade('/realtime/v1/websocket?vsn=2.0.0&apikey=inz_publishable_nope')
  assertEq(r.status, 401)
  assert(r.body.includes('Invalid API key'), r.body)
  const seen = join(rawClient({ params: { apikey: 'inz_publishable_nope' } }).realtime, 'badauth', {}, 1500)
  await waitFor(() => seen.has('TIMED_OUT') || seen.has('CHANNEL_ERROR'), 'failure status')
  assert(!seen.has('SUBSCRIBED'))
  await closeAll()
})

await step('send on unjoined topic errors', async () => {
  const sb = newClient()
  const msgs = []
  sb.realtime.socketAdapter.onMessage((m) => msgs.push(m))
  const seen = join(sb, 'was-joined')
  await seen.waitFor('SUBSCRIBED')
  const topic = seen.ch.topic
  const joinRef = msgs.find((m) => m.topic === topic && m.event === 'phx_reply')?.join_ref
  assert(joinRef, 'join_ref of the joined channel')
  assertEq(await sb.removeChannel(seen.ch), 'ok')
  for (const [ref, jr] of [['left-1', joinRef], ['left-2', null]]) {
    sb.realtime.socketAdapter.push({ topic, event: 'broadcast', payload: { type: 'broadcast', event: 'x', payload: {} }, ref, join_ref: jr })
    const reply = await waitFor(() => msgs.find((m) => m.ref === ref), `reply to ${ref}`)
    assertEq(reply.event, 'phx_reply')
    assertEq(reply.payload.status, 'error')
    assertEq(reply.payload.response.reason, 'unmatched topic')
  }
  await closeAll()
})

await step('vsn 1.0.0 client joins', async () => {
  const rt = rawClient({ params: { apikey: PUBLISHABLE_KEY }, vsn: '1.0.0' }).realtime
  assertEq(rt.vsn, '1.0.0')
  const seen = join(rt, 'v1-room', { broadcast: { self: true } })
  await seen.waitFor('SUBSCRIBED')
  assertEq(await rt.removeChannel(seen.ch), 'ok')
  await closeAll()
})

await step('signed-in user joins private channel', async () => {
  const { sb } = await signedIn()
  const seen = join(sb, 'secret-room', { private: true })
  await seen.waitFor('SUBSCRIBED')
  await closeAll()
})

await step('denied private channel gets CHANNEL_ERROR then CLOSED', async () => {
  const { sb } = await signedIn()
  const seen = join(sb, 'denied', { private: true })
  await seen.waitFor('CLOSED')
  assertEq(seen.statuses.join(','), 'CHANNEL_ERROR,CLOSED')
  assert(seen.errors[0].includes('Unauthorized'), seen.errors[0])
  await closeAll()
})

await step('anon denied on private channel', async () => {
  const seen = join(newClient(), 'secret-room', { private: true })
  await seen.waitFor('CLOSED')
  assertEq(seen.statuses.join(','), 'CHANNEL_ERROR,CLOSED')
  await closeAll()
})

await step('setAuth refresh keeps channel', async () => {
  const { sb, session } = await signedIn()
  const seen = join(sb, 'secret-room', { private: true })
  await seen.waitFor('SUBSCRIBED')
  const replies = []
  sb.realtime.socketAdapter.onMessage((m) => replies.push(m))
  await sb.realtime.setAuth(await mint(session.user.id, 3600))
  await waitFor(() => replies.some((m) => m.topic === seen.ch.topic && m.event === 'phx_reply' && m.payload.status === 'ok'), 'access_token reply')
  assertEq(sb.getChannels().length, 1)
  assertEq(seen.ch.state, 'joined')
  assert(!seen.has('CLOSED') && !seen.has('CHANNEL_ERROR'), `statuses ${seen.statuses}`)
  await closeAll()
})

await step('setAuth with expired token closes channel', async () => {
  const { sb, session } = await signedIn()
  const seen = join(sb, 'secret-room', { private: true })
  await seen.waitFor('SUBSCRIBED')
  await sb.realtime.setAuth(await mint(session.user.id, -600))
  await seen.waitFor('CLOSED')
  assert(seen.system.some((s) => s.status === 'error' && s.message.includes('Token has expired')), JSON.stringify(seen.system))
  await closeAll()
})

await step('signIn then signOut flows through accessToken', async () => {
  const sb = newClient()
  const pub = join(sb, 'public-b')
  await pub.waitFor('SUBSCRIBED')
  assertEq(sb.realtime.accessTokenValue, PUBLISHABLE_KEY)
  const { data, error } = await sb.auth.signInWithPassword({ email, password })
  assert(!error, error?.message)
  await waitFor(() => sb.realtime.accessTokenValue === data.session.access_token, 'token pushed on signIn')
  const priv = join(sb, 'secret-room', { private: true })
  await priv.waitFor('SUBSCRIBED')
  await sb.auth.signOut()
  await waitFor(() => sb.realtime.accessTokenValue === PUBLISHABLE_KEY, 'publishable key pushed on signOut')
  await priv.waitFor('CLOSED')
  assert(priv.system.some((s) => s.status === 'error' && s.message.includes('no longer have permission')), JSON.stringify(priv.system))
  assertEq(pub.ch.state, 'joined')
  await closeAll()
})

await step('join with expired JWT retries and succeeds after refresh', async () => {
  const { session } = await signedIn()
  await closeAll()
  let token = await mint(session.user.id, -600)
  const sb = newClient({ accessToken: async () => token })
  await waitFor(() => sb.realtime.accessTokenValue === token, 'initial token applied')
  const seen = join(sb, 'retry-room')
  await seen.waitFor('CHANNEL_ERROR')
  assert(seen.errors[0].includes('expired'), seen.errors[0])
  token = await mint(session.user.id, 3600)
  await sb.realtime.setAuth()
  await seen.waitFor('SUBSCRIBED')
  await closeAll()
})

await step('token expires while subscribed', async () => {
  const { session } = await signedIn()
  await closeAll()
  const sb = newClient()
  await sb.realtime.setAuth(await mint(session.user.id, 1))
  const seen = join(sb, 'secret-room', { private: true })
  await seen.waitFor('CLOSED', 20000)
  assert(seen.system.some((s) => s.status === 'error' && s.message.includes('Token has expired')), JSON.stringify(seen.system))
  await closeAll()
})

await step('token expires while subscribed (accessToken callback)', async () => {
  const { session } = await signedIn()
  await closeAll()
  const short = await mint(session.user.id, 2)
  const sb = newClient({ accessToken: async () => short })
  await waitFor(() => sb.realtime.accessTokenValue === short, 'initial token applied')
  const seen = join(sb, 'secret-room', { private: true })
  await seen.waitFor('SUBSCRIBED')
  await seen.waitFor('CLOSED', 20000)
  assert(seen.system.some((s) => s.status === 'error' && s.message.includes('Token has expired')), JSON.stringify(seen.system))
  await closeAll()
})

await step('replication_ready emits system ok', async () => {
  const seen = join(newClient(), 'repl', { broadcast: { replication_ready: true } })
  await seen.waitFor('SUBSCRIBED')
  await waitFor(() => seen.system.some((s) => s.status === 'ok' && s.message === 'Replication connection established'), 'replication system message')
  await closeAll()
})

await step('removeChannel leaves cleanly', async () => {
  const sb = newClient()
  const seen = join(sb, 'leave-me')
  await seen.waitFor('SUBSCRIBED')
  assertEq(await sb.removeChannel(seen.ch), 'ok')
  assertEq(sb.getChannels().length, 0)
  await closeAll()
})

await step('removeAllChannels', async () => {
  const sb = newClient()
  const all = ['a', 'b', 'c'].map((n) => join(sb, `many-${n}`))
  for (const s of all) await s.waitFor('SUBSCRIBED')
  const res = await sb.removeAllChannels()
  assertEq(res.join(','), 'ok,ok,ok')
  assertEq(sb.getChannels().length, 0)
  await closeAll()
})

await step('101st channel rejected', async () => {
  const sb = newClient()
  const first = []
  for (let i = 0; i < 100; i++) first.push(join(sb, `cap-${i}`))
  for (const s of first) await s.waitFor('SUBSCRIBED', 30000)
  const over = join(sb, 'cap-100')
  await over.waitFor('CHANNEL_ERROR')
  assert(over.errors[0].includes('ChannelRateLimitReached'), over.errors[0])
  assert(!over.has('SUBSCRIBED'))
  await closeAll()
})

await step('heartbeatCallback reports ok', async () => {
  const beats = []
  const sb = newClient({ realtime: { heartbeatIntervalMs: 300, heartbeatCallback: (s) => beats.push(s) } })
  const seen = join(sb, 'beat')
  await seen.waitFor('SUBSCRIBED')
  await waitFor(() => beats.includes('ok'), () => `heartbeat ok (saw ${beats})`)
  await closeAll()
})

// ---- postgres_changes ----

const SECRET_KEY = process.env.INSTANCEZ_SECRET_KEY
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
const QUIET_MS = 1000
const PC = (table, event = '*', extra = {}) => ({ event, schema: 'public', table, ...extra })
const admin = () => newClient({}, SECRET_KEY)
const must = ({ data, error }) => (assert(!error, `rest: ${error?.message}`), data)

// ---- broadcast helpers ----
const rand = () => Math.random().toString(36).slice(2, 10)
const msg = (event, payload) => ({ type: 'broadcast', event, payload })
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/
const hex = (buf) => Buffer.from(buf).toString('hex')
const BIG = 'x'.repeat(3_072_100)

// bchan subscribes `name` with a wildcard broadcast listener; got collects every message the channel sees.
const bchan = async (client, name, config = {}) => {
  const got = []
  const ch = client.channel(name, { config })
  ch.on('broadcast', { event: '*' }, (m) => got.push(m))
  const seen = { statuses: [], errors: [] }
  ch.subscribe((st, err) => {
    seen.statuses.push(st)
    if (err) seen.errors.push(err.message)
  })
  await waitFor(() => seen.statuses.includes('SUBSCRIBED'), () => `SUBSCRIBED (saw ${seen.statuses} ${seen.errors})`)
  return { ch, got, seen }
}
const rejection = async (p) => {
  try {
    await p
  } catch (e) {
    return e
  }
  throw new Error('expected a rejection')
}
const quiet = async (...bs) => {
  await sleep(QUIET_MS)
  for (const b of bs) assertEq(b.got.length, 0, `unexpected messages ${JSON.stringify(b.got)}`)
}
const arrived = (b, n = 1) => waitFor(() => b.got.length >= n, () => `${n} message(s), have ${b.got.length}`)
const peers = async (topic, { a = {}, b = {}, priv = false } = {}) => {
  const cfg = (c) => ({ ...(priv ? { private: true } : {}), ...c })
  const ca = priv ? (await signedIn()).sb : newClient()
  const cb = priv ? (await signedIn()).sb : newClient()
  return [await bchan(ca, topic, cfg(a)), await bchan(cb, topic, cfg(b)), ca, cb]
}

// watch subscribes one channel with the given postgres_changes bindings; events[i] collects binding i payloads.
const watch = async (client, specs, config = {}, { expect = 'SUBSCRIBED' } = {}) => {
  const ch = client.channel(`pc-${Math.random().toString(36).slice(2)}`, { config })
  const w = { ch, events: specs.map(() => []), system: [], statuses: [], errors: [], bcast: [] }
  ch.on('broadcast', { event: '*' }, (m) => w.bcast.push(m))
  specs.forEach((spec, i) => ch.on('postgres_changes', spec, (p) => w.events[i].push(p)))
  ch.on('system', {}, (p) => w.system.push(p))
  ch.subscribe((st, err) => {
    w.statuses.push(st)
    if (err) w.errors.push(err.message)
  })
  await waitFor(() => w.statuses.includes(expect), () => `status ${expect} (saw ${w.statuses} ${w.errors})`)
  w.pcSystem = (status) => w.system.filter((s) => s.extension === 'postgres_changes' && s.status === status)
  return w
}
const eventsOf = (w, i = 0, n = 1) => waitFor(() => w.events[i].length >= n && w.events[i], () => `${n} event(s) on binding ${i}, have ${w.events[i].length}`)
const expectQuiet = async (...ws) => {
  await sleep(QUIET_MS)
  for (const w of ws) for (const e of w.events) assertEq(e.length, 0, `unexpected events ${JSON.stringify(e)}`)
}

// rawJoin opens a vsn 1.0.0 socket and joins `topic` with the given postgres_changes bindings; raw collects text frames.
const rawJoin = async (topic, specs) => {
  const raw = []
  const ws = new globalThis.WebSocket(`${wsEndpoint}/websocket?apikey=${PUBLISHABLE_KEY}&vsn=1.0.0`)
  ws.onmessage = (m) => raw.push(String(m.data))
  await waitFor(() => ws.readyState === 1, 'raw socket open')
  ws.send(JSON.stringify({ topic, event: 'phx_join', ref: '1', join_ref: '1', payload: { config: { broadcast: { self: false }, presence: { key: '' }, private: false, postgres_changes: specs } } }))
  await waitFor(() => raw.some((r) => r.includes('"phx_reply"')), 'raw join reply')
  return { raw, ws }
}

await step('postgres_changes INSERT via REST insert', async () => {
  const w = await watch(newClient(), [PC('rt_full', 'INSERT')])
  const row = must(await admin().from('rt_full').insert({ title: 'ins', n: 1 }).select().single())
  const [p] = await eventsOf(w)
  assertEq(p.eventType, 'INSERT')
  assertEq(p.schema, 'public')
  assertEq(p.table, 'rt_full')
  deepEqual(p.new, { id: row.id, title: 'ins', n: 1 })
  deepEqual(p.old, {})
  deepEqual(p.errors, null)
  assert(!Number.isNaN(Date.parse(p.commit_timestamp)), `commit_timestamp ${p.commit_timestamp}`)
  assert(Date.now() - Date.parse(p.commit_timestamp) < 60000, 'commit_timestamp is recent')
  await closeAll()
})

await step('postgres_changes UPDATE old has pk only', async () => {
  const w = await watch(newClient(), [PC('rt_basic', 'UPDATE')])
  const a = admin()
  const row = must(await a.from('rt_basic').insert({ title: 'before' }).select().single())
  must(await a.from('rt_basic').update({ title: 'after' }).eq('id', row.id).select())
  const [p] = await eventsOf(w)
  assertEq(p.eventType, 'UPDATE')
  deepEqual(p.new, { id: row.id, title: 'after' })
  deepEqual(p.old, { id: row.id })
  await closeAll()
})

await step('postgres_changes UPDATE old full with old: full', async () => {
  const w = await watch(newClient(), [PC('rt_full', 'UPDATE')])
  const a = admin()
  const row = must(await a.from('rt_full').insert({ title: 'before', n: 1 }).select().single())
  must(await a.from('rt_full').update({ title: 'after', n: 2 }).eq('id', row.id).select())
  const [p] = await eventsOf(w)
  deepEqual(p.new, { id: row.id, title: 'after', n: 2 })
  deepEqual(p.old, { id: row.id, title: 'before', n: 1 })
  await closeAll()
})

const bootUsers = async () => {
  const email2 = `rt2_${Date.now()}_${Math.floor(Math.random() * 1e6)}@example.com`
  const sb2 = newClient()
  const up = await sb2.auth.signUp({ email: email2, password })
  assert(!up.error, `signUp2: ${up.error?.message}`)
  const a = await signedIn()
  const bSession = (await sb2.auth.signInWithPassword({ email: email2, password })).data.session
  await waitFor(() => sb2.realtime.accessTokenValue === bSession.access_token, 'user B token')
  return { a: { sb: a.sb, id: a.session.user.id }, b: { sb: sb2, id: bSession.user.id } }
}

await step('postgres_changes DELETE on RLS table old is pk only', async () => {
  const { a } = await bootUsers()
  const row = must(await a.sb.from('rt_items').insert({ title: 'mine', owner_id: a.id }).select().single())
  const w = await watch(a.sb, [PC('rt_items', 'DELETE')])
  must(await admin().from('rt_items').delete().eq('id', row.id).select())
  const [p] = await eventsOf(w)
  assertEq(p.eventType, 'DELETE')
  deepEqual(p.old, { id: row.id })
  deepEqual(p.new, {})
  await closeAll()
})

await step('postgres_changes DELETE filter on non-PK column of RLS table does not fire', async () => {
  const { a } = await bootUsers()
  const byTitle = await watch(a.sb, [PC('rt_items', 'DELETE', { filter: 'title=eq.secret-title' })])
  const adm = admin()
  const row = must(await adm.from('rt_items').insert({ title: 'secret-title', owner_id: a.id }).select().single())
  const byId = await watch(a.sb, [PC('rt_items', 'DELETE', { filter: `id=eq.${row.id}` })])
  must(await adm.from('rt_items').delete().eq('id', row.id).select())
  const [p] = await eventsOf(byId)
  deepEqual(p.old, { id: row.id })
  await expectQuiet(byTitle)
  await closeAll()
})

await step('postgres_changes filter eq/in/neq', async () => {
  const c = newClient()
  const eq = await watch(c, [PC('rt_full', 'INSERT', { filter: 'n=eq.2' })])
  const inn = await watch(c, [PC('rt_full', 'INSERT', { filter: 'n=in.(1,3)' })])
  const neq = await watch(c, [PC('rt_full', 'INSERT', { filter: 'n=neq.2' })])
  must(await admin().from('rt_full').insert([1, 2, 3].map((n) => ({ title: 'f', n }))))
  const ns = (w) => w.events[0].map((p) => p.new.n).sort()
  await waitFor(() => inn.events[0].length === 2 && neq.events[0].length === 2 && eq.events[0].length === 1, 'filtered events')
  await sleep(QUIET_MS)
  deepEqual(ns(eq), [2])
  deepEqual(ns(inn), [1,3])
  deepEqual(ns(neq), [1,3])
  await closeAll()
})

await step("postgres_changes event '*' receives all three", async () => {
  const w = await watch(newClient(), [PC('rt_full', '*')])
  const a = admin()
  const row = must(await a.from('rt_full').insert({ title: 'star', n: 1 }).select().single())
  must(await a.from('rt_full').update({ n: 2 }).eq('id', row.id).select())
  must(await a.from('rt_full').delete().eq('id', row.id).select())
  await eventsOf(w, 0, 3)
  await sleep(300)
  assertEq(w.events[0].map((p) => p.eventType).join(','), 'INSERT,UPDATE,DELETE')
  deepEqual(w.events[0][2].old, { id: row.id, title: 'star', n: 2 })
  await closeAll()
})

await step('postgres_changes two bindings same channel both fire with correct ids', async () => {
  const w = await watch(newClient(), [PC('rt_full', 'INSERT'), PC('rt_full', 'INSERT', { filter: 'n=eq.1' }), PC('rt_basic', 'INSERT')])
  const ids = w.ch.bindings.postgres_changes.map((b) => b.id)
  assertEq(new Set(ids).size, 3, `distinct binding ids ${ids}`)
  assert(ids.every((i) => Number.isInteger(i) && i !== 0), `ids ${ids}`)
  const a = admin()
  must(await a.from('rt_full').insert({ title: 'one', n: 1 }))
  await eventsOf(w, 0)
  await eventsOf(w, 1)
  must(await a.from('rt_full').insert({ title: 'nine', n: 9 }))
  must(await a.from('rt_basic').insert({ title: 'basic' }))
  await eventsOf(w, 2)
  await sleep(300)
  assertEq(w.events[0].length, 2, 'unfiltered binding fires for both rt_full inserts')
  assertEq(w.events[1].length, 1, 'n=eq.1 binding fires once')
  assertEq(w.events[2].length, 1, 'rt_basic binding fires once')
  assertEq(w.events[1][0].new.title, 'one')
  assertEq(w.events[2][0].table, 'rt_basic')
  await closeAll()
})

await step("postgres_changes RLS hides other user's rows", async () => {
  const { a, b } = await bootUsers()
  const wa = await watch(a.sb, [PC('rt_items', 'INSERT')])
  const wb = await watch(b.sb, [PC('rt_items', 'INSERT')])
  const adm = admin()
  must(await adm.from('rt_items').insert({ title: 'for-a', owner_id: a.id }))
  must(await adm.from('rt_items').insert({ title: 'for-b', owner_id: b.id }))
  await eventsOf(wa)
  await eventsOf(wb)
  await sleep(QUIET_MS)
  deepEqual(wa.events[0].map((p) => p.new.title), ["for-a"])
  deepEqual(wb.events[0].map((p) => p.new.title), ["for-b"])
  await closeAll()
})

await step('postgres_changes invalid filter -> system error, channel still SUBSCRIBED for broadcast', async () => {
  const w = await watch(newClient(), [PC('rt_full', 'INSERT', { filter: 'n=bogus.1' })])
  await waitFor(() => w.pcSystem('error').length > 0, 'postgres_changes system error')
  assert(w.pcSystem('error')[0].message.length > 0, 'error message present')
  assertEq(w.ch.state, 'joined')
  assertEq(w.statuses.join(','), 'SUBSCRIBED')
  must(await admin().from('rt_full').insert({ title: 'x', n: 1 }))
  await expectQuiet(w)
  const peer = await bchan(newClient(), w.ch.subTopic)
  assertEq(await peer.ch.send(msg('still-alive', { after: 'bad-filter' })), 'ok')
  await waitFor(() => w.bcast.length === 1, 'broadcast on the channel with the invalid filter')
  deepEqual(w.bcast, [msg('still-alive', { after: 'bad-filter' })])
  await closeAll()
})

await step('postgres_changes table without realtime -> system error', async () => {
  const w = await watch(newClient(), [PC('rt_plain', 'INSERT')])
  await waitFor(() => w.pcSystem('error').length > 0, 'system error')
  const m = w.pcSystem('error')[0].message
  assert(m.startsWith('Unable to subscribe to changes with given parameters'), m)
  assert(m.includes('table: rt_plain'), m)
  must(await admin().from('rt_plain').insert({ title: 'x' }))
  await expectQuiet(w)
  await closeAll()
})

await step('postgres_changes change via rpc is delivered', async () => {
  const w = await watch(newClient(), [PC('rt_full', 'INSERT')])
  must(await admin().rpc('rt_add_full', { p_title: 'from-rpc' }))
  const [p] = await eventsOf(w)
  assertEq(p.new.title, 'from-rpc')
  assertEq(p.table, 'rt_full')
  await closeAll()
})

await step('postgres_changes Prefer tx=rollback delivers nothing', async () => {
  const w = await watch(newClient(), [PC('rt_full', 'INSERT')])
  const a = admin()
  must(await a.from('rt_full').insert({ title: 'rolled-back', n: 1 }).rollback())
  await expectQuiet(w)
  must(await a.from('rt_full').insert({ title: 'committed', n: 2 }))
  const [p] = await eventsOf(w)
  assertEq(p.new.title, 'committed')
  await closeAll()
})

await step('postgres_changes too many changes -> system error', async () => {
  const w = await watch(newClient(), [PC('rt_full', 'INSERT')])
  must(await admin().from('rt_full').insert(Array.from({ length: 10 }, (_, i) => ({ title: 'bulk', n: i }))))
  await waitFor(() => w.pcSystem('error').length > 0, 'TooManyChanges system error')
  const m = w.pcSystem('error')[0].message
  assert(/^TooManyChanges: more than 5 changes in one transaction exceed max_changes_per_tx \(5\); refetch$/.test(m), m)
  assertEq(w.events[0].length, 0, 'no partial inserts delivered')
  must(await admin().from('rt_full').insert({ title: 'small', n: 1 }))
  const [p] = await eventsOf(w)
  assertEq(p.new.title, 'small')
  await closeAll()
})

await step('postgres_changes postgres_changes_options.wait SUBSCRIBED after reply', async () => {
  const w = await watch(newClient(), [PC('rt_full', 'INSERT')], { postgres_changes_options: { wait: true } })
  must(await admin().from('rt_full').insert({ title: 'right-after', n: 1 }))
  const [p] = await eventsOf(w)
  assertEq(p.new.title, 'right-after')
  await closeAll()
})

await step('postgres_changes wait true with invalid filter gives CHANNEL_ERROR', async () => {
  const w = await watch(newClient(), [PC('rt_full', 'INSERT', { filter: 'n=bogus.1' })], { postgres_changes_options: { wait: true } }, { expect: 'CHANNEL_ERROR' })
  assert(w.errors[0].includes('RealtimeDisabledForConfiguration:'), w.errors[0])
  assert(!w.statuses.includes('SUBSCRIBED'), `statuses ${w.statuses}`)
  await closeAll()
})

await step('postgres_changes same filter different select gets two payload shapes', async () => {
  const w = await watch(newClient(), [PC('rt_full', 'INSERT', { select: ['id'] }), PC('rt_full', 'INSERT')])
  const row = must(await admin().from('rt_full').insert({ title: 'shape', n: 7 }).select().single())
  const [narrow] = await eventsOf(w, 0)
  const [wide] = await eventsOf(w, 1)
  deepEqual(narrow.new, { id: row.id })
  deepEqual(wide.new, { id: row.id, title: 'shape', n: 7 })
  await closeAll()
})

await step('postgres_changes DELETE filter on non-PK column does not fire with old pk', async () => {
  const sb = newClient()
  const byTitle = await watch(sb, [PC('rt_basic', 'DELETE', { filter: 'title=eq.gone' })])
  const a = admin()
  const row = must(await a.from('rt_basic').insert({ title: 'gone' }).select().single())
  const byId = await watch(sb, [PC('rt_basic', 'DELETE', { filter: `id=eq.${row.id}` })])
  must(await a.from('rt_basic').delete().eq('id', row.id).select())
  const [p] = await eventsOf(byId)
  deepEqual(p.old, { id: row.id })
  await expectQuiet(byTitle)
  await closeAll()
})

await step('postgres_changes vsn 1.0.0 postgres_changes', async () => {
  const rt = rawClient({ params: { apikey: PUBLISHABLE_KEY }, vsn: '1.0.0' }).realtime
  const w = await watch({ channel: (n, o) => rt.channel(n, o) }, [PC('rt_basic', 'INSERT')])
  const { raw, ws } = await rawJoin('realtime:raw-v1', [PC('rt_basic', 'INSERT')])
  const row = must(await admin().from('rt_basic').insert({ title: 'v1' }).select().single())
  const [p] = await eventsOf(w)
  const frame = JSON.parse(await waitFor(() => raw.find((r) => r.includes('"postgres_changes"') && r.includes('"columns"')), 'raw v1 change frame'))
  assert(!Array.isArray(frame), 'v1 frame is an object, not a v2 array')
  assertEq(frame.topic, 'realtime:raw-v1')
  assertEq(frame.event, 'postgres_changes')
  assertEq(frame.payload.data.type, 'INSERT')
  assertEq(frame.payload.data.record.id, row.id)
  ws.close()
  deepEqual(p.new, { id: row.id, title: 'v1' })
  assertEq(p.eventType, 'INSERT')
  await closeAll()
})

await step('postgres_changes types round-trip', async () => {
  const w = await watch(newClient(), [PC('rt_types', 'INSERT')])
  const { raw, ws } = await rawJoin('realtime:raw-types', [PC('rt_types', 'INSERT')])
  const rowId = Math.floor(Math.random() * 1e9)
  const uid = '3f2b8a1e-5d4c-4b6a-9e0f-1a2b3c4d5e6f'
  must(await admin().from('rt_types').insert({
    id: rowId, big: '9007199254740993', num: '12345.6789', flag: true, uid,
    ts: '2026-12-12T10:11:12.345+00:00', doc: { a: [1, { b: null }] }, tags: ['x', 'y z'], nothing: null,
  }))
  const [p] = await eventsOf(w)
  assertEq(p.new.id, rowId)
  assertEq(p.new.big, 9007199254740992, 'int8 decodes to nearest double')
  assertEq(p.new.num, 12345.6789)
  assertEq(p.new.flag, true)
  assertEq(p.new.uid, uid)
  assertEq(new Date(p.new.ts).toISOString(), '2026-12-12T10:11:12.345Z')
  deepEqual(p.new.doc, { a: [1, { b: null }] })
  deepEqual(p.new.tags, ['x', 'y z'])
  assertEq(p.new.nothing, null)
  const frame = await waitFor(() => raw.find((r) => r.includes('"postgres_changes"') && r.includes('"columns"')), 'raw change frame')
  assert(frame.includes('"big":9007199254740993'), `wire keeps int8 exact: ${frame}`)
  const cols = Object.fromEntries(JSON.parse(frame).payload.data.columns.map((c) => [c.name, c.type]))
  deepEqual(cols, { id: 'int8', big: 'int8', num: 'numeric', flag: 'bool', uid: 'uuid', ts: 'timestamptz', doc: 'jsonb', tags: '_text', nothing: 'text' })
  ws.close()
  await closeAll()
})

// ---- broadcast ----
await step('broadcast JSON between two clients', async () => {
  const t = `bc-json-${rand()}`
  const [a, b] = await peers(t)
  const payload = { n: 1, nested: { list: [1, 'two', null], ok: true }, s: 'x' }
  assertEq(await a.ch.send(msg('ping', payload)), 'ok')
  await arrived(b)
  deepEqual(b.got, [msg('ping', payload)])
  await quiet(a)
  await closeAll()
})

await step('broadcast self true', async () => {
  const t = `bc-self-${rand()}`
  const [a, b] = await peers(t, { a: { broadcast: { self: true } } })
  await a.ch.send(msg('me', { v: [1, 2] }))
  await arrived(a)
  await arrived(b)
  deepEqual(a.got, [msg('me', { v: [1, 2] })])
  deepEqual(b.got, [msg('me', { v: [1, 2] })])
  await closeAll()
})

await step('broadcast ack resolves ok', async () => {
  const t = `bc-ack-${rand()}`
  const [a, b] = await peers(t, { a: { broadcast: { ack: true } } })
  assertEq(await a.ch.send(msg('acked', { k: 'v' })), 'ok')
  await arrived(b)
  deepEqual(b.got, [msg('acked', { k: 'v' })])
  await closeAll()
})

await step('broadcast ack on oversized payload resolves error', async () => {
  const t = `bc-big-${rand()}`
  const [a, b] = await peers(t, { a: { broadcast: { ack: true } } })
  assertEq(await a.ch.send(msg('big', { blob: BIG })), 'error')
  await quiet(b)
  assertEq(await a.ch.send(msg('small', { fine: true })), 'ok')
  await arrived(b)
  deepEqual(b.got, [msg('small', { fine: true })])
  await closeAll()
})

await step('broadcast binary (ArrayBuffer) round-trips', async () => {
  const t = `bc-bin-${rand()}`
  const [a, b] = await peers(t, { a: { broadcast: { ack: true } } })
  const all = Uint8Array.from({ length: 256 }, (_, i) => i)
  assertEq(await a.ch.send(msg('bin', all.buffer)), 'ok')
  assertEq(await a.ch.send(msg('empty', new ArrayBuffer(0))), 'ok')
  await arrived(b, 2)
  assertEq(b.got[0].event, 'bin')
  assertEq(hex(b.got[0].payload), hex(all))
  assertEq(b.got[1].event, 'empty')
  assertEq(b.got[1].payload.byteLength, 0)
  await closeAll()
})

await step('broadcast send before subscribe falls back to REST batch', async () => {
  const t = `bc-rest-${rand()}`
  const b = await bchan(newClient(), t)
  const unjoined = newClient().channel(t)
  assertEq(await unjoined.send(msg('via-rest', { n: 7 })), 'ok')
  await arrived(b)
  deepEqual(b.got, [msg('via-rest', { n: 7 })])
  assertEq(await unjoined.send(msg('too-big', { blob: BIG })), 'error')
  assertEq(await unjoined.send({ ...msg('persisted', {}), persist: true }), 'error')
  await sleep(QUIET_MS)
  assertEq(b.got.length, 1, 'too-big and persist-denied sends were not delivered')
  await closeAll()
})

await step('broadcast httpSend public 202', async () => {
  const t = `bc-http-${rand()}`
  const b = await bchan(newClient(), t)
  const res = await newClient().channel(t).httpSend('h', { a: [1, { b: null }], u: 'é' })
  deepEqual(res, { success: true })
  await arrived(b)
  deepEqual(b.got, [msg('h', { a: [1, { b: null }], u: 'é' })])
  assert((await rejection(newClient().channel(t).httpSend('h', null))).message.includes('Payload is required'))
  await closeAll()
})

await step('broadcast httpSend binary', async () => {
  const t = `bc-httpbin-${rand()}`
  const b = await bchan(newClient(), t)
  deepEqual(await newClient().channel(t).httpSend('hb', new Uint8Array([9, 8, 7, 0, 255])), { success: true })
  await arrived(b)
  assertEq(b.got[0].event, 'hb')
  assertEq(hex(b.got[0].payload), '09080700ff')
  await closeAll()
})

await step('broadcast httpSend private denied rejects with "Unauthorized"', async () => {
  const t = `denied-${rand()}`
  const err = await rejection(newClient().channel(t, { config: { private: true } }).httpSend('x', { a: 1 }))
  assertEq(err.message, 'Unauthorized')
  await closeAll()
})

await step('broadcast httpSend persist public rejects client-side', async () => {
  const err = await rejection(newClient().channel(`bc-pub-${rand()}`).httpSend('x', { a: 1 }, { persist: true }))
  assertEq(err.message, 'Realtime httpSend() cannot store a message on a public channel.')
  await closeAll()
})

await step('broadcast httpSend persist without permission still delivers', async () => {
  const t = `room:np-${rand()}`
  const [, b, ca] = await peers(t, { priv: true })
  deepEqual(await ca.channel(t, { config: { private: true } }).httpSend('np', { x: 1 }, { persist: true }), { success: true })
  await arrived(b)
  deepEqual(b.got, [msg('np', { x: 1 })])
  const late = await bchan((await signedIn()).sb, t, { private: true, broadcast: { replay: { since: 0, limit: 100 } } })
  await quiet(late)
  await closeAll()
})

await step('broadcast httpSend persist ttl 0 rejects', async () => {
  const t = `vault:ttl-${rand()}`
  const [, b, ca] = await peers(t, { priv: true })
  for (const ttl of [0, 259201, -5]) {
    const err = await rejection(ca.channel(t, { config: { private: true } }).httpSend('x', { a: 1 }, { persist: { ttl } }))
    assertEq(err.message, 'persist ttl must be a positive integer of seconds from 1 to 259200', `ttl ${ttl}`)
  }
  await quiet(b)
  await closeAll()
})

await step('broadcast httpSend oversize rejects with Payload size exceeds tenant limit', async () => {
  const t = `bc-hbig-${rand()}`
  const b = await bchan(newClient(), t)
  const err = await rejection(newClient().channel(t).httpSend('big', { blob: BIG }))
  assertEq(err.message, 'Unprocessable Entity')
  const raw = await fetch(`${URL}/realtime/v1/api/broadcast/${t}/events/big`, {
    method: 'POST',
    headers: { apikey: PUBLISHABLE_KEY, 'content-type': 'application/json' },
    body: JSON.stringify({ blob: BIG }),
  })
  assertEq(raw.status, 422)
  assert((await raw.text()).includes('Payload size exceeds tenant limit'), 'oversize message in 422 body')
  await quiet(b)
  await closeAll()
})

await step('broadcast REST status codes', async () => {
  const post = (path, body, headers = {}) =>
    fetch(`${URL}/realtime/v1/api/broadcast${path}`, { method: 'POST', headers: { 'content-type': 'application/json', ...headers }, body })
  const ok = { apikey: PUBLISHABLE_KEY }
  const one = JSON.stringify({ messages: [{ topic: 'x', event: 'e', payload: {} }] })
  const noKey = await post('', one)
  assertEq(noKey.status, 401)
  deepEqual(await noKey.json(), { message: 'Unauthorized' })
  assertEq((await post('', one, ok)).status, 202)
  const text = await post('/x/events/e', 'hi', { ...ok, 'content-type': 'text/plain' })
  assertEq(text.status, 415)
  deepEqual(await text.json(), { message: 'Unsupported content type' })
  assertEq((await post('', JSON.stringify({ messages: [] }), ok)).status, 422)
  const many = JSON.stringify({ messages: Array.from({ length: 101 }, () => ({ topic: 'x', event: 'e', payload: {} })) })
  const limited = await post('', many, ok)
  assertEq(limited.status, 429)
  deepEqual(await limited.json(), { message: 'Too many messages to broadcast, please reduce the batch size' })
  const priv = await post('', JSON.stringify({ messages: [{ topic: 'room:x', event: 'e', payload: {}, private: true }] }), ok)
  assertEq(priv.status, 202)
  await closeAll()
})

await step('broadcast 1500-frame burst arrives delayed, complete and in order', async () => {
  const t = `bc-burst-${rand()}`
  const [a, b] = await peers(t)
  for (let i = 0; i < 1500; i++) a.ch.send(msg('burst', { i }))
  await waitFor(() => b.got.length >= 1500, () => `1500 messages, have ${b.got.length}`, 60000)
  await sleep(300)
  assertEq(b.got.length, 1500, 'no duplicates')
  deepEqual(b.got.map((m) => m.payload.i), Array.from({ length: 1500 }, (_, i) => i))
  await closeAll()
})

await step('broadcast persist without persistence policy resolves persistence_unauthorized but peers receive', async () => {
  const t = `room:nopersist-${rand()}`
  const [a, b] = await peers(t, { priv: true, a: { broadcast: { ack: true } } })
  assertEq(await a.ch.send({ ...msg('np', { k: 1 }), persist: true }), 'persistence_unauthorized')
  await arrived(b)
  deepEqual(b.got, [msg('np', { k: 1 })])
  await closeAll()
})

await step('broadcast private channel send/receive with policy', async () => {
  const t = `room:p-${rand()}`
  const [a, b] = await peers(t, { priv: true, a: { broadcast: { ack: true } } })
  const pub = await bchan(newClient(), t)
  assertEq(await a.ch.send(msg('secret', { s: 1 })), 'ok')
  await arrived(b)
  deepEqual(b.got, [msg('secret', { s: 1 })])
  await quiet(pub)

  const ro = `ro:${rand()}`
  const [wa, wb] = await peers(ro, { priv: true, a: { broadcast: { ack: true } } })
  assertEq(await wa.ch.send(msg('nope', {})), 'error')
  assertEq(await wa.ch.send({ ...msg('nope', {}), persist: true }), 'unauthorized')
  await quiet(wb)
  await closeAll()
})

await step('broadcast persist via send({persist:true}) then new client replays it with meta.replayed', async () => {
  const t = `vault:replay-${rand()}`
  const [a, b] = await peers(t, { priv: true, a: { broadcast: { ack: true } } })
  const ids = []
  for (const seq of [1, 2, 3]) {
    assertEq(await a.ch.send({ ...msg('saved', { seq }), persist: true }), 'ok')
    await arrived(b, seq)
    assert(UUID.test(b.got[seq - 1].meta?.id), `live persisted message carries meta.id: ${JSON.stringify(b.got[seq - 1])}`)
    assert(!b.got[seq - 1].meta.replayed, 'live copy is not marked replayed')
    ids.push(b.got[seq - 1].meta.id)
  }
  const since = Date.now() - 60000
  const c = await bchan((await signedIn()).sb, t, { private: true, broadcast: { replay: { since, limit: 2 } } })
  await arrived(c, 2)
  await sleep(300)
  deepEqual(c.got, [2, 3].map((seq, i) => ({ ...msg('saved', { seq }), meta: { replayed: true, id: ids[i + 1] } })))
  const all = await bchan((await signedIn()).sb, t, { private: true, broadcast: { replay: { since, limit: 100 } } })
  await arrived(all, 3)
  deepEqual(all.got.map((m) => m.payload.seq), [1, 2, 3])
  const future = await bchan((await signedIn()).sb, t, { private: true, broadcast: { replay: { since: Date.now() + 3_600_000, limit: 10 } } })
  await quiet(future)
  await closeAll()
})

await step('broadcast httpSend persist then replay', async () => {
  const t = `vault:http-${rand()}`
  const [, b, ca] = await peers(t, { priv: true })
  deepEqual(await ca.channel(t, { config: { private: true } }).httpSend('h', { v: 1 }, { persist: { ttl: 3600 } }), { success: true })
  await arrived(b)
  const id = b.got[0].meta?.id
  assert(UUID.test(id), `meta.id ${JSON.stringify(b.got[0])}`)
  const c = await bchan((await signedIn()).sb, t, { private: true, broadcast: { replay: { since: Date.now() - 60000 } } })
  await arrived(c)
  deepEqual(c.got, [{ ...msg('h', { v: 1 }), meta: { replayed: true, id } }])
  await closeAll()
})

await step('broadcast persist ttl expires from replay', async () => {
  const t = `vault:ttl-${rand()}`
  const [a] = await peers(t, { priv: true, a: { broadcast: { ack: true } } })
  const early = (await signedIn()).sb
  const late = (await signedIn()).sb
  assertEq(await a.ch.send({ ...msg('short', { s: 1 }), persist: { ttl: 3 } }), 'ok')
  assertEq(await a.ch.send({ ...msg('bad', {}), persist: { ttl: 0 } }), 'persistence_invalid_ttl')
  assertEq(await a.ch.send({ ...msg('bad', {}), persist: { ttl: 259201 } }), 'persistence_invalid_ttl')
  const since = Date.now() - 60000
  const first = await bchan(early, t, { private: true, broadcast: { replay: { since } } })
  await arrived(first)
  assertEq(first.got[0].event, 'short')
  await sleep(3300)
  const second = await bchan(late, t, { private: true, broadcast: { replay: { since } } })
  await quiet(second)
  await closeAll()
})

await step('broadcast realtime.send from rpc reaches private subscriber with meta.id', async () => {
  const t = `room:ann-${rand()}`
  const { sb } = await signedIn()
  const b = await bchan((await signedIn()).sb, t, { private: true })
  must(await sb.rpc('rt_announce', { p_topic: t, p_event: 'announce', p_body: { text: 'hi', n: 2 } }))
  await arrived(b)
  const id = b.got[0].meta?.id
  assert(UUID.test(id), `meta.id ${JSON.stringify(b.got[0])}`)
  deepEqual(b.got[0], { ...msg('announce', { text: 'hi', n: 2, id }), meta: { id } })
  must(await sb.rpc('rt_announce_bin', { p_topic: t, p_event: 'blob', p_hex: 'deadbeef00' }))
  await arrived(b, 2)
  assertEq(b.got[1].event, 'blob')
  assertEq(hex(b.got[1].payload), 'deadbeef00')
  assert(UUID.test(b.got[1].meta?.id), 'binary meta.id')
  const before = b.got.length
  must(await newClient().rpc('rt_announce', { p_topic: t, p_event: 'anon', p_body: { x: 1 } }))
  await sleep(QUIET_MS)
  assertEq(b.got.length, before, 'anon send is swallowed, nothing delivered')
  await closeAll()
})

await step('broadcast broadcast_changes from a trigger', async () => {
  const b = await bchan((await signedIn()).sb, 'bc-changes', { private: true })
  const a = admin()
  const row = must(await a.from('rt_bc').insert({ note: 'one' }).select().single())
  must(await a.from('rt_bc').update({ note: 'two' }).eq('id', row.id).select())
  must(await a.from('rt_bc').delete().eq('id', row.id).select())
  await arrived(b, 3)
  deepEqual(b.got.map((m) => m.event), ['INSERT', 'UPDATE', 'DELETE'])
  const [ins, upd, del] = b.got.map((m) => m.payload)
  const base = { table: 'rt_bc', schema: 'public' }
  deepEqual(ins, { ...base, id: b.got[0].meta.id, operation: 'INSERT', record: { id: row.id, note: 'one' }, old_record: null })
  deepEqual(upd, { ...base, id: b.got[1].meta.id, operation: 'UPDATE', record: { id: row.id, note: 'two' }, old_record: { id: row.id, note: 'one' } })
  deepEqual(del, { ...base, id: b.got[2].meta.id, operation: 'DELETE', record: null, old_record: { id: row.id, note: 'two' } })
  await closeAll()
})

await step('broadcast vsn 1.0.0 client receives JSON broadcast from vsn 2.0.0 sender', async () => {
  const t = `bc-v1in-${rand()}`
  const v1 = await bchan(rawClient({ params: { apikey: PUBLISHABLE_KEY }, vsn: '1.0.0' }).realtime, t)
  const v2 = await bchan(newClient(), t, { broadcast: { ack: true } })
  assertEq(await v2.ch.send(msg('bin', new Uint8Array([1, 2, 3]).buffer)), 'ok')
  assertEq(await v2.ch.send(msg('json', { from: 'v2', list: [1, 2] })), 'ok')
  await arrived(v1)
  await sleep(300)
  deepEqual(v1.got, [msg('json', { from: 'v2', list: [1, 2] })])
  await closeAll()
})

await step('broadcast vsn 1.0.0 broadcast both directions', async () => {
  const t = `bc-v1both-${rand()}`
  const v1 = await bchan(rawClient({ params: { apikey: PUBLISHABLE_KEY }, vsn: '1.0.0' }).realtime, t, { broadcast: { ack: true } })
  const v2 = await bchan(newClient(), t, { broadcast: { ack: true } })
  assertEq(await v1.ch.send(msg('up', { dir: 'v1->v2' })), 'ok')
  await arrived(v2)
  deepEqual(v2.got, [msg('up', { dir: 'v1->v2' })])
  assertEq(await v2.ch.send(msg('down', { dir: 'v2->v1' })), 'ok')
  await arrived(v1)
  deepEqual(v1.got, [msg('down', { dir: 'v2->v1' })])
  await closeAll()
})

await step('broadcast unicode topic and event', async () => {
  const t = `室内-🚀-${rand()}`
  const ev = 'événement-🎉-日本語'
  const longEv = 'é'.repeat(127) + 'a'
  assertEq(Buffer.byteLength(longEv), 255)
  const [a, b] = await peers(t, { a: { broadcast: { ack: true } } })
  const payload = { msg: 'héllo 🌍', fam: '👩‍👩‍👧', zh: '你好' }
  assertEq(await a.ch.send(msg(ev, payload)), 'ok')
  assertEq(await a.ch.send(msg(longEv, { long: true })), 'ok')
  deepEqual(await newClient().channel(t).httpSend(ev, payload), { success: true })
  await arrived(b, 3)
  deepEqual(b.got, [msg(ev, payload), msg(longEv, { long: true }), msg(ev, payload)])
  await closeAll()
})

// ---- presence ----
const PHX_REF = /^[A-Za-z0-9_-]{22}$/
const noRef = (metas) => metas.map(({ presence_ref, ...m }) => (assert(PHX_REF.test(presence_ref), `presence_ref ${presence_ref}`), m))
const plain = (state) => Object.fromEntries(Object.entries(state).map(([k, v]) => [k, noRef(v)]))
const byName = (a, b) => String(a.name).localeCompare(String(b.name))

// pchan subscribes with presence listeners; ev collects sync/join/leave and system messages.
const pchan = async (client, name, config = {}, { expect = 'SUBSCRIBED', onSubscribed } = {}) => {
  const p = { ev: { sync: 0, join: [], leave: [] }, system: [], statuses: [], errors: [] }
  const ch = (p.ch = client.channel(name, { config }))
  ch.on('presence', { event: 'sync' }, () => p.ev.sync++)
  ch.on('presence', { event: 'join' }, (e) => p.ev.join.push(e))
  ch.on('presence', { event: 'leave' }, (e) => p.ev.leave.push(e))
  ch.on('system', {}, (e) => p.system.push(e))
  ch.subscribe((st, err) => {
    p.statuses.push(st)
    if (err) p.errors.push(err.message)
    if (st === 'SUBSCRIBED') onSubscribed?.(ch)
  })
  p.state = () => plain(ch.presenceState())
  p.stateIs = (want, ms) => waitFor(() => { try { deepEqual(p.state(), want); return true } catch { return false } }, () => `state ${JSON.stringify(p.state())} to equal ${JSON.stringify(want)}`, ms)
  await waitFor(() => p.statuses.includes(expect), () => `${expect} (saw ${p.statuses} ${p.errors})`)
  return p
}
const ptrack = async (p, meta) => assertEq(await p.ch.track(meta), 'ok')
const presenceQuiet = async (...ps) => {
  const before = ps.map((p) => [p.ev.sync, p.ev.join.length, p.ev.leave.length])
  await sleep(QUIET_MS)
  ps.forEach((p, i) => deepEqual([p.ev.sync, p.ev.join.length, p.ev.leave.length], before[i], 'no presence frames'))
}
const prand = () => `pr-${rand()}`

await step('presence sync shows both clients', async () => {
  const t = prand()
  const a = await pchan(newClient(), t, { presence: { key: 'ada' } })
  const b = await pchan(newClient(), t, { presence: { key: 'bob' } })
  await waitFor(() => a.ev.sync >= 1 && b.ev.sync >= 1, 'initial empty sync')
  deepEqual(a.state(), {})
  deepEqual(b.state(), {})
  await ptrack(a, { name: 'Ada', n: 1 })
  await b.stateIs({ ada: [{ name: 'Ada', n: 1 }] })
  await ptrack(b, { name: 'Bob', nested: { u: '🚀', arr: [1, null] } })
  const want = { ada: [{ name: 'Ada', n: 1 }], bob: [{ name: 'Bob', nested: { u: '🚀', arr: [1, null] } }] }
  await a.stateIs(want)
  await b.stateIs(want)
  const refs = Object.values(a.ch.presenceState()).flat().map((m) => m.presence_ref)
  assertEq(new Set(refs).size, 2, 'distinct presence_ref per meta')
  const late = await pchan(newClient(), t)
  await late.stateIs(want)
  assertEq(late.ev.join.length, 2, 'late joiner gets a join per key from state')
  await closeAll()
})

await step('presence join/leave events fire with newPresences/leftPresences', async () => {
  const t = prand()
  const a = await pchan(newClient(), t, { presence: { key: 'ada' } })
  const b = await pchan(newClient(), t, { presence: { key: 'bob' } })
  await ptrack(a, { name: 'Ada' })
  await waitFor(() => b.ev.join.length === 1, 'b sees join')
  const [j] = b.ev.join
  assertEq(j.event, 'join')
  assertEq(j.key, 'ada')
  deepEqual(j.currentPresences, [])
  deepEqual(noRef(j.newPresences), [{ name: 'Ada' }])
  await waitFor(() => a.ev.join.length === 1, 'tracker gets its own join')
  assertEq(a.ev.join[0].key, 'ada')
  assertEq(await a.ch.untrack(), 'ok')
  await waitFor(() => b.ev.leave.length === 1, 'b sees leave')
  const [l] = b.ev.leave
  assertEq(l.key, 'ada')
  deepEqual(l.currentPresences, [])
  deepEqual(l.leftPresences, j.newPresences, 'leave carries the same meta and presence_ref as the join')
  assertEq(b.ev.join.length, 1, 'no extra joins')
  await closeAll()
})

await step('presence track update replaces meta', async () => {
  const t = prand()
  const a = await pchan(newClient(), t, { presence: { key: 'ada' } })
  const b = await pchan(newClient(), t, { presence: { key: 'bob' } })
  await ptrack(a, { status: 'online' })
  await b.stateIs({ ada: [{ status: 'online' }] })
  const oldRef = b.ch.presenceState().ada[0].presence_ref
  await ptrack(a, { status: 'away' })
  await b.stateIs({ ada: [{ status: 'away' }] })
  const newRef = b.ch.presenceState().ada[0].presence_ref
  assert(newRef !== oldRef, 'update gets a new presence_ref')
  await waitFor(() => b.ev.join.length === 2 && b.ev.leave.length === 1, () => `joins ${b.ev.join.length} leaves ${b.ev.leave.length}`)
  deepEqual(b.ev.join[1].currentPresences.map((m) => m.presence_ref), [oldRef])
  deepEqual(noRef(b.ev.join[1].newPresences), [{ status: 'away' }])
  assert(b.ev.join[1].newPresences.every((m) => !('phx_ref_prev' in m) && !('phx_ref' in m)), 'phx_ref and phx_ref_prev are not exposed')
  deepEqual(b.ev.leave[0].leftPresences.map((m) => m.presence_ref), [oldRef])
  deepEqual(b.ev.leave[0].currentPresences.map((m) => m.presence_ref), [newRef])
  await ptrack(a, {})
  await b.stateIs({ ada: [{}] })
  await a.stateIs({ ada: [{}] })
  await closeAll()
})

await step('presence ignores client-sent phx_ref', async () => {
  const t = prand()
  const [a, b] = [await pchan(newClient(), t, { presence: { key: 'ada' } }), await pchan(newClient(), t)]
  await ptrack(a, { phx_ref: 'forged', phx_ref_prev: 'forged', ok: 1 })
  await b.stateIs({ ada: [{ ok: 1 }] })
  await closeAll()
})

await step('presence untrack fires leave', async () => {
  const t = prand()
  const a = await pchan(newClient(), t, { presence: { key: 'ada' } })
  const b = await pchan(newClient(), t)
  assertEq(await a.ch.untrack(), 'ok')
  await presenceQuiet(b)
  assertEq(b.ev.leave.length, 0, 'untrack without track emits nothing')
  await ptrack(a, { name: 'Ada' })
  await b.stateIs({ ada: [{ name: 'Ada' }] })
  assertEq(await a.ch.untrack(), 'ok')
  await b.stateIs({})
  await a.stateIs({})
  assertEq(b.ev.leave.length, 1)
  assertEq(await a.ch.untrack(), 'ok')
  await ptrack(a, { name: 'Ada2' })
  await b.stateIs({ ada: [{ name: 'Ada2' }] })
  await closeAll()
})

await step('presence removeChannel fires leave for peers', async () => {
  const t = prand()
  const sa = newClient()
  const a = await pchan(sa, t, { presence: { key: 'ada' } })
  const b = await pchan(newClient(), t)
  await ptrack(a, { name: 'Ada' })
  await b.stateIs({ ada: [{ name: 'Ada' }] })
  assertEq(await sa.removeChannel(a.ch), 'ok')
  await b.stateIs({})
  assertEq(b.ev.leave.length, 1)
  deepEqual(noRef(b.ev.leave[0].leftPresences), [{ name: 'Ada' }])
  const sc = newClient()
  const c = await pchan(sc, t, { presence: { key: 'cy' } })
  await ptrack(c, { name: 'Cy' })
  await b.stateIs({ cy: [{ name: 'Cy' }] })
  await sc.realtime.disconnect()
  await b.stateIs({}, 20000)
  await closeAll()
})

await step('presence same key from two clients gives two metas', async () => {
  const t = prand()
  const a = await pchan(newClient(), t, { presence: { key: 'shared' } })
  const b = await pchan(newClient(), t, { presence: { key: 'shared' } })
  const c = await pchan(newClient(), t, { presence: { key: 'other' } })
  await ptrack(a, { name: 'tab1' })
  await ptrack(b, { name: 'tab2' })
  const both = () => c.state().shared?.slice().sort(byName)
  await waitFor(() => both()?.length === 2, 'two metas under one key')
  deepEqual(both(), [{ name: 'tab1' }, { name: 'tab2' }])
  assertEq(Object.keys(c.state()).join(), 'shared')
  await a.ch.untrack()
  await c.stateIs({ shared: [{ name: 'tab2' }] })
  deepEqual(c.ev.leave.at(-1).currentPresences.map((m) => m.name), ['tab2'])
  await closeAll()
})

await step('presence key: generated, custom, numeric, unicode, oversized', async () => {
  const t = prand()
  const a = await pchan(newClient(), t)
  const b = await pchan(newClient(), t)
  const num = await pchan(newClient(), t, { presence: { key: 42 } })
  const uni = await pchan(newClient(), t, { presence: { key: '用户-🚀' } })
  const nul = await pchan(newClient(), t, { presence: { key: null } })
  for (const [p, name] of [[a, 'a'], [b, 'b'], [num, 'num'], [uni, 'uni'], [nul, 'nul']]) await ptrack(p, { name })
  await waitFor(() => Object.keys(a.state()).length === 5, () => `keys ${Object.keys(a.state())}`)
  const keys = Object.keys(a.state())
  assert(keys.includes('42') && keys.includes('用户-🚀'), `keys ${keys}`)
  const gen = keys.filter((k) => k !== '42' && k !== '用户-🚀')
  assertEq(gen.length, 3)
  gen.forEach((k) => assert(UUID.test(k), `generated key is a uuid: ${k}`))
  assertEq(new Set(gen).size, 3, 'generated keys are unique')
  assertEq(a.state()['42'][0].name, 'num')

  const big = await pchan(newClient(), prand(), { presence: { key: 'k'.repeat(1025) } }, { expect: 'CHANNEL_ERROR' })
  assert(big.errors[0].includes('PresenceKeyTooLarge'), big.errors[0])
  const edge = await pchan(newClient(), prand(), { presence: { key: 'é'.repeat(512) } })
  await ptrack(edge, { ok: 1 })
  const obj = await pchan(newClient(), prand(), { presence: { key: { a: 1 } } }, { expect: 'CHANNEL_ERROR' })
  assert(obj.errors[0].includes('PresenceKeyInvalid'), obj.errors[0])
  await closeAll()
})

await step('presence track payload validation', async () => {
  const t = prand()
  const sb = newClient()
  const replies = []
  sb.realtime.socketAdapter.onMessage((m) => m.event === 'phx_reply' && replies.push(m))
  const a = await pchan(sb, t, { presence: { key: 'ada' } })
  const b = await pchan(newClient(), t)
  for (const bad of ['str', [1, 2], 7, null]) {
    const ref = sb.realtime.socketAdapter.makeRef()
    sb.realtime.socketAdapter.push({ topic: a.ch.topic, event: 'presence', payload: { type: 'presence', event: 'track', payload: bad }, ref, join_ref: a.ch.channelAdapter.getChannel().joinRef() })
    const r = await waitFor(() => replies.find((m) => m.ref === ref), `reply to ${JSON.stringify(bad)}`)
    assertEq(r.payload.status, 'error', JSON.stringify(bad))
    assertEq(r.payload.response.reason, 'Presence track payload must be a map', JSON.stringify(bad))
  }
  const ref = sb.realtime.socketAdapter.makeRef()
  sb.realtime.socketAdapter.push({ topic: a.ch.topic, event: 'presence', payload: { type: 'presence', event: 'bogus' }, ref, join_ref: a.ch.channelAdapter.getChannel().joinRef() })
  const r = await waitFor(() => replies.find((m) => m.ref === ref), 'reply to unknown event')
  assertEq(r.payload.status, 'error')
  deepEqual(r.payload.response, {})
  await presenceQuiet(b)
  assertEq(b.ev.join.length, 0, 'rejected tracks store nothing')
  await closeAll()
})

await step('presence track on an unjoined topic replies unmatched topic', async () => {
  const sb = newClient()
  const replies = []
  sb.realtime.socketAdapter.onMessage((m) => m.event === 'phx_reply' && replies.push(m))
  const a = await pchan(sb, prand())
  const topic = a.ch.topic
  const joinRef = a.ch.channelAdapter.getChannel().joinRef()
  assertEq(await sb.removeChannel(a.ch), 'ok')
  for (const [ref, jr] of [['pt-1', joinRef], ['pt-2', null]]) {
    sb.realtime.socketAdapter.push({ topic, event: 'presence', payload: { type: 'presence', event: 'track', payload: { a: 1 } }, ref, join_ref: jr })
    const r = await waitFor(() => replies.find((m) => m.ref === ref), `reply to ${ref}`)
    assertEq(r.payload.status, 'error')
    assertEq(r.payload.response.reason, 'unmatched topic')
  }
  await closeAll()
})

await step('presence private channel read and write allowed', async () => {
  const t = `room:pp-${rand()}`
  const a = await pchan((await signedIn()).sb, t, { private: true, presence: { key: 'ada' } })
  const b = await pchan((await signedIn()).sb, t, { private: true, presence: { key: 'bob' } })
  await ptrack(a, { name: 'Ada' })
  await b.stateIs({ ada: [{ name: 'Ada' }] })
  const pub = await pchan(newClient(), t)
  await pub.stateIs({}, 5000)
  await ptrack(pub, { name: 'public-twin' })
  await b.stateIs({ ada: [{ name: 'Ada' }] })
  await presenceQuiet(a, b)
  await closeAll()
})

await step('presence private denied without presence policy', async () => {
  const wt = `nopresw:${rand()}`
  const wa = await pchan((await signedIn()).sb, wt, { private: true, broadcast: { ack: true }, presence: { key: 'ada' } })
  const wb = await pchan((await signedIn()).sb, wt, { private: true, presence: { key: 'bob' } })
  assertEq(await wa.ch.track({ name: 'Ada' }), 'error', 'no presence write')
  assertEq(await wa.ch.send({ type: 'broadcast', event: 'x', payload: {} }), 'ok', 'broadcast write still allowed')
  assertEq(wa.ch.state, 'joined')
  await presenceQuiet(wa, wb)
  deepEqual(wb.state(), {})
  assertEq(wb.ev.join.length, 0)

  const rt = `nopresr:${rand()}`
  const ra = await pchan((await signedIn()).sb, rt, { private: true, presence: { key: 'ada' } })
  const rb = await pchan((await signedIn()).sb, rt, { private: true, presence: { key: 'bob' } })
  assertEq(await ra.ch.track({ name: 'Ada' }), 'ok', 'write allowed without read')
  await presenceQuiet(ra, rb)
  deepEqual(ra.state(), {})
  deepEqual(rb.state(), {})
  assertEq(ra.ev.sync + rb.ev.sync, 0, 'no presence frames without presence read')

  const anon = await pchan(newClient(), `nopresr:${rand()}`, { private: true }, { expect: 'CHANNEL_ERROR' })
  assert(anon.errors[0].includes('Unauthorized'), anon.errors[0])
  await closeAll()
})

await step('presence setAuth dropping presence write removes presence', async () => {
  const { sb, session } = await signedIn()
  const t = `wdrop:${rand()}`
  const writer = '00000000-0000-0000-0000-0000000000aa'
  await sb.realtime.setAuth(await mint(writer, 3600))
  const a = await pchan(sb, t, { private: true, presence: { key: 'ada' } })
  const b = await pchan((await signedIn()).sb, t, { private: true, presence: { key: 'bob' } })
  await ptrack(a, { name: 'Ada' })
  await b.stateIs({ ada: [{ name: 'Ada' }] })
  await sb.realtime.setAuth(await mint(session.user.id, 3600))
  await b.stateIs({}, 10000)
  assertEq(b.ev.leave.length, 1)
  assertEq(a.ch.state, 'joined', 'channel survives losing write')
  assertEq(await a.ch.track({ name: 'again' }), 'error', 'write is gone')
  await b.stateIs({})
  await sb.realtime.setAuth(await mint(writer, 3600))
  assertEq(await a.ch.track({ name: 'back' }), 'ok', 'write restored')
  await b.stateIs({ ada: [{ name: 'back' }] })
  await closeAll()
})

await step('presence sixth track within 30 s closes channel with system error', async () => {
  const t = prand()
  const sa = newClient()
  const a = await pchan(sa, t, { presence: { key: 'ada' } })
  const b = await pchan(newClient(), t)
  for (let i = 1; i <= 5; i++) await ptrack(a, { i })
  await b.stateIs({ ada: [{ i: 5 }] })
  a.ch.track({ i: 6 }).catch(() => {})
  await waitFor(() => a.statuses.includes('CLOSED'), () => `CLOSED (saw ${a.statuses})`)
  assert(a.system.some((s) => s.status === 'error' && s.message === 'Client presence rate limit exceeded'), JSON.stringify(a.system))
  await b.stateIs({})
  assertEq(b.ev.join.length, 5, 'five accepted tracks, sixth rejected')
  await b.ch.untrack()
  const fresh = await pchan(newClient(), t, { presence: { key: 'ada2' } })
  await ptrack(fresh, { ok: 1 })
  await closeAll()
})

await step('presence oversized track closes channel with Track message size exceeded', async () => {
  const t = prand()
  const a = await pchan(newClient(), t, { presence: { key: 'ada' } })
  const b = await pchan(newClient(), t)
  await ptrack(a, { small: true })
  await b.stateIs({ ada: [{ small: true }] })
  a.ch.track({ big: BIG }).catch(() => {})
  await waitFor(() => a.statuses.includes('CLOSED'), () => `CLOSED (saw ${a.statuses})`)
  assert(a.system.some((s) => s.status === 'error' && s.message.includes('Track message size exceeded')), JSON.stringify(a.system))
  await b.stateIs({})
  await closeAll()
})

await step('presence vsn 1.0.0 sync', async () => {
  const t = prand()
  const v1 = await pchan(rawClient({ params: { apikey: PUBLISHABLE_KEY }, vsn: '1.0.0' }).realtime, t, { presence: { key: 'v1' } })
  const v2 = await pchan(newClient(), t, { presence: { key: 'v2' } })
  await ptrack(v1, { who: 'v1', u: '🚀' })
  await v2.stateIs({ v1: [{ who: 'v1', u: '🚀' }] })
  await ptrack(v2, { who: 'v2' })
  const want = { v1: [{ who: 'v1', u: '🚀' }], v2: [{ who: 'v2' }] }
  await v1.stateIs(want)
  await v2.stateIs(want)
  assertEq(await v1.ch.untrack(), 'ok')
  await v2.stateIs({ v2: [{ who: 'v2' }] })
  await closeAll()
})

await step('presence token expires while tracked, peers see leave', async () => {
  const { session } = await signedIn()
  await closeAll()
  const ttl = 8
  const token = await mint(session.user.id, ttl)
  const expiresAt = Date.now() + ttl * 1000
  const sa = newClient()
  await sa.realtime.setAuth(token)
  const t = prand()
  const a = await pchan(sa, t, { presence: { key: 'ada' } })
  const b = await pchan(newClient(), t, { presence: { key: 'bob' } })
  await ptrack(a, { name: 'Ada' })
  await b.stateIs({ ada: [{ name: 'Ada' }] })
  assert(Date.now() < expiresAt - 1000, 'setup finished before the token expired')
  await b.stateIs({}, 20000)
  assert(Date.now() < expiresAt + 8000, 'leave within a few seconds of expiry')
  assertEq(b.ev.leave.length, 1)
  await waitFor(() => a.statuses.includes('CLOSED'), 'tracked client closed')
  assert(a.system.some((s) => s.status === 'error' && s.message.includes('Token has expired')), JSON.stringify(a.system))
  await closeAll()
})

await step('presence rejoin after phx_error re-tracks via subscribe callback', async () => {
  const t = prand()
  const sa = newClient()
  let subscribed = 0
  const a = await pchan(sa, t, { presence: { key: 'ada' } }, { onSubscribed: (ch) => (subscribed++, ch.track({ name: 'Ada', run: subscribed })) })
  const b = await pchan(newClient(), t, { presence: { key: 'bob' } })
  await b.stateIs({ ada: [{ name: 'Ada', run: 1 }] })
  a.ch.channelAdapter.getChannel().trigger('phx_error', {})
  await waitFor(() => subscribed === 2, () => `rejoined (subscribed ${subscribed}, statuses ${a.statuses})`, 20000)
  await b.stateIs({ ada: [{ name: 'Ada', run: 2 }] })
  await a.stateIs({ ada: [{ name: 'Ada', run: 2 }] })
  assert(b.ev.leave.length >= 1, 'old entry left on rejoin')
  assertEq(b.ev.join.length, 2)
  await closeAll()
})

await closeAll()
process.exit(failures ? 1 : 0)
