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

// watch subscribes one channel with the given postgres_changes bindings; events[i] collects binding i payloads.
const watch = async (client, specs, config = {}, { expect = 'SUBSCRIBED' } = {}) => {
  const ch = client.channel(`pc-${Math.random().toString(36).slice(2)}`, { config })
  const w = { ch, events: specs.map(() => []), system: [], statuses: [], errors: [] }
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

await closeAll()
process.exit(failures ? 1 : 0)
