import { readFileSync } from 'node:fs'
import WebSocket from 'ws'
import { newClient, SECRET, PUBLISHABLE } from '../procs.mjs'
import { assert, assertEq, waitFor, sleep, metric } from '../util.mjs'
import { deepStrictEqual as deepEqual } from 'node:assert/strict'

const msg = (event, payload) => ({ type: 'broadcast', event, payload })
const isProbe = (m) => m.event === 'probe'
const seqs = (got) => got.filter((m) => !isProbe(m)).map((m) => m.payload.seq)
const messagesPerSecond = (() => {
  const m = /messages_per_second:\s*(\d+)/.exec(readFileSync(new URL('../instancez.yaml', import.meta.url), 'utf8'))
  if (!m) throw new Error('messages_per_second not found in instancez.yaml')
  return Number(m[1])
})()
const range = (n, from = 0) => Array.from({ length: n }, (_, i) => from + i)
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/

// listen joins `topic` on a fresh client and records every broadcast the channel receives.
const listen = async (stack, topic, { gateway, config = {}, client } = {}) => {
  const sb = client ?? (await newClient(stack, { gateway }))
  const got = []
  const statuses = []
  const ch = sb.channel(topic, { config })
  ch.on('broadcast', { event: '*' }, (m) => got.push(m))
  ch.subscribe((s) => statuses.push(s))
  const l = { sb, ch, got, statuses, last: () => statuses[statuses.length - 1] }
  await waitFor(() => statuses.includes('SUBSCRIBED'), () => `${topic} SUBSCRIBED (saw ${statuses})`, 30000)
  return l
}

const counter = async (stack, procs, path) => {
  let sum = 0
  for (const p of procs) sum += metric(await stack.metrics(p), 'instancez_realtime_broadcasts_total', `path="${path}"`)
  return sum
}
const forwards = (stack) => stack.upstream.log.filter((e) => e.path.endsWith('/_events')).length

// fence sends a probe after the traffic under test and waits for every target to get it, so earlier strays have already arrived.
let fences = 0
const fence = async (sender, targets) => {
  const id = `f${fences++}`
  await sender.ch.send(msg('probe', { id }))
  await waitFor(() => targets.every((t) => t.got.some((m) => isProbe(m) && m.payload.id === id)), `fence ${id} reaches every target`, 15000)
}

// spanning probes until every target hears the sender, i.e. the topic's cross-gateway routing is in effect.
const spanning = async (sender, targets) => {
  let n = 0
  await waitFor(() => (sender.ch.send(msg('probe', { id: `s${n++}` })), targets.every((t) => t.got.some(isProbe))), 'probes reach every target', 20000)
  await fence(sender, targets)
}

const sendSeqs = async (ch, from, n, gapMs = 0) => {
  for (let i = from; i < from + n; i++) {
    assertEq(await ch.send(msg('seq', { seq: i })), 'ok')
    if (gapMs) await sleep(gapMs)
  }
}

const signedIn = async (stack, email) => {
  const sb = await newClient(stack)
  const creds = { email, password: 'hunter2hunter2' }
  const up = await sb.auth.signUp(creds)
  if (up.error && !/already/i.test(up.error.message)) throw new Error(`signUp: ${up.error.message}`)
  const { data, error } = await sb.auth.signInWithPassword(creds)
  assert(!error, `signIn: ${error?.message}`)
  await waitFor(() => sb.realtime.accessTokenValue === data.session.access_token, 'realtime token = session token')
  return sb
}

const kind3 = ({ topic, event, payload, joinRef = '1', ref = '' }) => {
  const enc = new TextEncoder()
  const [jr, rf, tp, ev, body] = [joinRef, ref, topic, event, JSON.stringify(payload)].map((x) => enc.encode(x))
  return Buffer.concat([Buffer.from([3, jr.length, rf.length, tp.length, ev.length, 0, 1]), jr, rf, tp, ev, body])
}

// rawV2 opens a vsn 2.0.0 socket through the front proxy and joins `topic`; frames collects every text frame.
const rawV2 = async (stack, topic) => {
  const u = new URL(stack.url)
  const ws = new WebSocket(`ws://localhost:${u.port}/realtime/v1/websocket?apikey=${PUBLISHABLE}&vsn=2.0.0`)
  const frames = []
  ws.on('message', (d, isBinary) => !isBinary && frames.push(JSON.parse(d.toString())))
  ws.on('error', () => {})
  await new Promise((resolve, reject) => (ws.once('open', resolve), ws.once('error', reject)))
  const config = { broadcast: { self: false }, presence: { key: '' }, postgres_changes: [], private: false }
  ws.send(JSON.stringify(['1', '1', topic, 'phx_join', { config }]))
  const reply = await waitFor(() => frames.find((f) => f[3] === 'phx_reply' && f[2] === topic), `join reply on ${topic}`, 20000)
  assertEq(reply[4].status, 'ok')
  return { ws, frames }
}

const restBatch = (stack, count, topic = 'rest-load') =>
  fetch(`${stack.url}/realtime/v1/api/broadcast`, {
    method: 'POST',
    headers: { apikey: PUBLISHABLE, 'content-type': 'application/json' },
    body: JSON.stringify({ messages: Array.from({ length: count }, (_, i) => ({ topic, event: 'seq', payload: { seq: i } })) }),
  })

export const cases = [
  {
    name: 'broadcast: cursor stream 30 msg/s for 10 s, zero loss on one gateway',
    stack: { serves: 1, gateways: 1 },
    async run(stack) {
      const [sender, ...receivers] = [await listen(stack, 'cursor', { gateway: 0 }), ...(await Promise.all([0, 0, 0].map((g) => listen(stack, 'cursor', { gateway: g }))))]
      const fastBefore = await counter(stack, ['gw0'], 'fast')
      const forwardsBefore = forwards(stack)
      const total = 300
      const start = Date.now()
      for (let i = 0; i < total; i++) {
        sender.ch.send(msg('move', { seq: i, x: i * 2, y: -i }))
        await sleep(Math.max(0, start + (i + 1) * (10000 / total) - Date.now()))
      }
      await waitFor(() => receivers.every((r) => r.got.length === total), () => `receivers have ${receivers.map((r) => r.got.length)}`, 5000)
      await fence(sender, receivers)
      for (const r of receivers) {
        deepEqual(seqs(r.got), range(total))
        deepEqual(r.got[7], msg('move', { seq: 7, x: 14, y: -7 }))
      }
      assertEq(sender.got.length, 0, 'sender excluded by self:false')
      assertEq((await counter(stack, ['gw0'], 'fast')) - fastBefore, total + 1, 'every frame plus the fence took the fast path')
      assertEq(forwards(stack) - forwardsBefore, 0, 'zero serve calls during the stream')
    },
  },

  {
    name: 'broadcast: clients split across 2 gateways, fast and serve path flip',
    stack: { serves: 2, gateways: 2 },
    async run(stack) {
      const a = await listen(stack, 'split', { gateway: 0 })
      const b = await listen(stack, 'split', { gateway: 0 })
      const c = await listen(stack, 'split', { gateway: 1 })
      await spanning(a, [b, c])
      const fast0 = await counter(stack, ['gw0', 'gw1'], 'fast')
      const serve0 = await counter(stack, ['serve0', 'serve1'], 'serve')
      await sendSeqs(a.ch, 0, 20)
      await waitFor(() => seqs(b.got).length >= 20 && seqs(c.got).length >= 20, () => `b=${b.got.length} c=${c.got.length}`, 15000)
      assertEq(await counter(stack, ['gw0', 'gw1'], 'fast'), fast0, 'spanning topic never takes the fast path')
      assertEq((await counter(stack, ['serve0', 'serve1'], 'serve')) - serve0, 20, 'serve path counted')
      await fence(a, [b, c])
      deepEqual(seqs(b.got), range(20))
      deepEqual(seqs(c.got), range(20))

      const rest = await restBatch(stack, 3, 'split')
      assertEq(rest.status, 202)
      await waitFor(() => seqs(b.got).length >= 23 && seqs(c.got).length >= 23, 'REST batch reaches both gateways', 15000)
      await fence(a, [b, c])
      deepEqual(seqs(b.got).slice(20), [0, 1, 2])
      deepEqual(seqs(c.got).slice(20), [0, 1, 2])
      assertEq(a.got.length, 3, 'REST sender has no self exclusion')

      await c.sb.removeChannel(c.ch)
      let next = 100
      await waitFor(async () => {
        await sendSeqs(a.ch, next++, 1)
        await sleep(150)
        return (await counter(stack, ['gw0', 'gw1'], 'fast')) > fast0
      }, 'topic returns to the fast path after the last remote client leaves', 20000)
      const fast1 = await counter(stack, ['gw0', 'gw1'], 'fast')
      const serve1 = await counter(stack, ['serve0', 'serve1'], 'serve')
      const from = next
      await sendSeqs(a.ch, from, 20)
      await waitFor(() => seqs(b.got).includes(from + 19), 'b gets the fast-path burst', 15000)
      assertEq(seqs(b.got).filter((s) => s >= from).length, 20)
      assertEq((await counter(stack, ['gw0', 'gw1'], 'fast')) - fast1, 20)
      assertEq((await counter(stack, ['serve0', 'serve1'], 'serve')) - serve1, 0, 'no serve path once local again')
    },
  },

  {
    name: 'broadcast: kill -9 serve, fast path keeps flowing',
    stack: { serves: 1, gateways: 1, env: { INSTANCEZ_GATEWAY_FORWARD_TIMEOUT: '3s' } },
    async run(stack) {
      const a = await listen(stack, 'nodb', { gateway: 0 })
      const b = await listen(stack, 'nodb', { gateway: 0 })
      await sendSeqs(a.ch, 0, 5)
      await waitFor(() => b.got.length >= 5, 'baseline delivered')
      await stack.kill('serve0')
      const before = forwards(stack)
      await sendSeqs(a.ch, 5, 100, 10)
      await waitFor(() => b.got.length >= 105, () => `b has ${b.got.length}`, 15000)
      deepEqual(seqs(b.got), range(105))
      assertEq(forwards(stack), before, 'no serve calls while serve is dead')
      assertEq(b.last(), 'SUBSCRIBED')
      await stack.restart('serve0')
      await sendSeqs(a.ch, 105, 5)
      await waitFor(() => b.got.length >= 110, 'delivery continues after serve returns')
      deepEqual(seqs(b.got), range(110))
    },
  },

  {
    name: 'broadcast: socket burst of 3000 frames is limited, delayed and counted; REST over the limit gets 429',
    stack: { serves: 1, gateways: 1 },
    async run(stack) {
      const isolationMs = (3000 / messagesPerSecond / 4) * 1000
      const a = await listen(stack, 'flood', { gateway: 0 })
      const b = await listen(stack, 'flood', { gateway: 0 })
      const other = [await listen(stack, 'calm', { gateway: 0 }), await listen(stack, 'calm', { gateway: 0 })]
      for (let i = 0; i < 3000; i++) a.ch.send(msg('seq', { seq: i }))
      await waitFor(async () => metric(await stack.metrics('gw0'), 'instancez_realtime_rate_limited_total', 'kind="messages"') >= 1, 'rate_limited_total{kind="messages"} counted', 15000)
      assert(b.got.length < 3000, `burst is delayed, not instant (${b.got.length} delivered)`)
      await other[0].ch.send(msg('hello', { seq: 1 }))
      await waitFor(() => other[1].got.length === 1, 'an unrelated socket is unaffected during the burst', isolationMs)
      const flooded = b.got.length
      assert(flooded < 3000, `unrelated delivery arrived mid-burst (${flooded} of 3000 flood frames delivered)`)
      await waitFor(() => b.got.length >= 3000, () => `b has ${b.got.length}`, 60000)
      await fence(a, [b])
      deepEqual(seqs(b.got), range(3000))
      assertEq(a.last(), 'SUBSCRIBED', 'burst below the backlog cap keeps the channel')

      const limited = []
      for (let i = 0; i < 6; i++) limited.push(await restBatch(stack, 100))
      const statuses = limited.map((r) => r.status)
      assertEq(statuses[0], 202)
      assert(statuses.includes(429), `REST over messages_per_second gets 429 (saw ${statuses})`)
      const body = await limited[statuses.indexOf(429)].json()
      assert(['You have exceeded your rate limit', 'Too many messages to broadcast, please reduce the batch size'].includes(body.message), JSON.stringify(body))
      assertEq((await restBatch(stack, 101)).status, 429)
      assert(metric(await stack.metrics('serve0'), 'instancez_realtime_rate_limited_total', 'kind="messages"') >= 1, 'REST rate limit counted on serve')
    },
  },

  {
    name: 'broadcast: kill -9 gateway during a broadcast burst, survivors lose nothing and the rest resume',
    stack: { serves: 2, gateways: 2 },
    async run(stack) {
      const sender = await listen(stack, 'killbc', { gateway: 1 })
      const survivor = await listen(stack, 'killbc', { gateway: 1 })
      const victim = await listen(stack, 'killbc', { gateway: 0 })
      await spanning(sender, [survivor, victim])
      let next = 0
      let stop = false
      const burst = (async () => {
        while (!stop) {
          sender.ch.send(msg('seq', { seq: next++ }))
          await sleep(20)
        }
      })()
      await waitFor(() => seqs(victim.got).length >= 20, 'victim is receiving')
      await stack.kill('gw0')
      await waitFor(() => victim.last() === 'SUBSCRIBED' && stack.rows(`gateway_id = 'gw1'`).then((r) => r.length === 3), 'victim rejoined on gw1', 60000)
      const resumedAt = next
      await waitFor(() => next >= resumedAt + 60, 'burst continues after rejoin')
      stop = true
      await burst
      const sent = next
      await waitFor(() => seqs(survivor.got).length >= sent, () => `survivor has ${survivor.got.length}/${sent}`, 20000)
      await fence(sender, [survivor])
      deepEqual(seqs(survivor.got), range(sent), 'survivor saw every frame once, in order')
      const tail = seqs(victim.got).filter((s) => s >= resumedAt + 5)
      deepEqual(tail, range(sent - resumedAt - 5, resumedAt + 5), 'rejoined client gets every later frame without gaps')
      assertEq(new Set(seqs(victim.got)).size, seqs(victim.got).length, 'no duplicates after rejoin')
    },
  },

  {
    name: 'broadcast: persisted messages survive full restart, replay after reconnect',
    stack: { serves: 1, gateways: 1 },
    async run(stack) {
      const email = `vault_${Date.now()}@example.com`
      const topic = `vault:restart-${Date.now()}`
      const cfg = { private: true, broadcast: { ack: true } }
      const a = await listen(stack, topic, { client: await signedIn(stack, email), config: cfg })
      const b = await listen(stack, topic, { client: await signedIn(stack, email), config: { private: true } })
      for (let seq = 1; seq <= 3; seq++) assertEq(await a.ch.send({ ...msg('saved', { seq }), persist: true }), 'ok')
      await waitFor(() => b.got.length >= 3, 'live copies')
      const ids = b.got.map((m) => m.meta?.id)
      ids.forEach((id) => assert(UUID.test(id), `meta.id ${id}`))

      await stack.kill('gw0')
      await stack.kill('serve0')
      await stack.restart('serve0')
      await stack.restart('gw0')

      const since = Date.now() - 600000
      const c = await listen(stack, topic, { client: await signedIn(stack, email), config: { private: true, broadcast: { replay: { since, limit: 100 } } } })
      const d = await listen(stack, topic, { client: await signedIn(stack, email), config: { private: true } })
      await waitFor(() => c.got.length >= 3, () => `replayed ${c.got.length}`, 20000)
      await fence(d, [c])
      deepEqual(c.got.filter((m) => !isProbe(m)), [1, 2, 3].map((seq, i) => ({ ...msg('saved', { seq }), meta: { replayed: true, id: ids[i] } })))
    },
  },

  {
    name: 'broadcast: forged topic in a raw kind 3 frame is rejected',
    stack: { serves: 1, gateways: 1 },
    async run(stack) {
      const victim = await listen(stack, 'victim', { gateway: 0 })
      const mine = await listen(stack, 'mine', { gateway: 0 })
      const raw = await rawV2(stack, 'realtime:mine')
      raw.ws.send(kind3({ topic: 'realtime:mine', event: 'legit', payload: { ok: true } }))
      await waitFor(() => mine.got.length === 1, 'well-formed frame on the joined topic is delivered')
      deepEqual(mine.got, [msg('legit', { ok: true })])

      raw.ws.send(kind3({ topic: 'realtime:victim', event: 'forged', payload: { evil: 1 }, ref: '9' }))
      const reply = await waitFor(() => raw.frames.find((f) => f[1] === '9'), 'reply to the forged frame')
      assertEq(reply[3], 'phx_reply')
      assertEq(reply[4].status, 'error')
      assertEq(reply[4].response.reason, 'unmatched topic')
      raw.ws.send(kind3({ topic: 'realtime:victim', event: 'forged', payload: { evil: 2 }, joinRef: 'nope' }))
      raw.ws.send(kind3({ topic: 'realtime:mine', event: 'legit', payload: { ok: 2 } }))
      await waitFor(() => mine.got.length === 2, 'a legit frame sent after the forged ones is delivered')
      assertEq(victim.got.length, 0, 'victim never sees a forged frame')
      assertEq(mine.got.length, 2)
      raw.ws.close()
    },
  },

  {
    name: 'broadcast: CORS preflight on the REST endpoints',
    stack: { serves: 1, gateways: 1 },
    async run(stack) {
      for (const path of ['/realtime/v1/api/broadcast', '/realtime/v1/api/broadcast/room/events/typing']) {
        const res = await fetch(`${stack.url}${path}`, {
          method: 'OPTIONS',
          headers: { origin: 'https://app.example.com', 'access-control-request-method': 'POST', 'access-control-request-headers': 'apikey,authorization,content-type' },
        })
        assert(res.status === 200 || res.status === 204, `${path} preflight status ${res.status}`)
        assertEq(res.headers.get('access-control-allow-origin'), 'https://app.example.com', `${path} allow-origin`)
        const allowed = (res.headers.get('access-control-allow-headers') || '').toLowerCase()
        for (const h of ['apikey', 'authorization', 'content-type']) assert(allowed.includes(h) || allowed === '*', `${path} allow-headers lacks ${h}: ${allowed}`)
        assert(/POST/i.test(res.headers.get('access-control-allow-methods') || '*'), `${path} allow-methods`)
      }
    },
  },
]
