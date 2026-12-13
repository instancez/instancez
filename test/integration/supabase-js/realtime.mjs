// supabase-js realtime compatibility harness. Exits non-zero on any failed step.
// Env: INSTANCEZ_URL, INSTANCEZ_PUBLISHABLE_KEY, INSTANCEZ_SECRET_KEY, RT_MODE (inprocess|gateway|disabled), RT_ONLY (comma list of step prefixes).
import { createClient } from '@supabase/supabase-js'
import { RealtimeClient } from '@supabase/realtime-js'
import http from 'node:http'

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

await closeAll()
process.exit(failures ? 1 : 0)
