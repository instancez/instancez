import { newClient, rawClient } from '../procs.mjs'
import { assert, assertEq, waitFor, sleep, KNOBS } from '../util.mjs'
import { deepStrictEqual as deepEqual } from 'node:assert/strict'

const topicOf = (name) => `realtime:${name}`
const presenceRows = async (stack, where = 'true', args = []) =>
  (await stack.db.query(`SELECT conn_id, key, phx_ref FROM realtime.presence WHERE ${where}`, args)).rows

// member joins `name` with a presence key and records every join and leave event.
const member = async (stack, name, key, { gateway, track = true, meta } = {}) => {
  const sb = await newClient(stack, { gateway })
  const m = { sb, key, join: [], leave: [], statuses: [] }
  m.ch = sb.channel(name, { config: { presence: { key } } })
  m.ch.on('presence', { event: 'sync' }, () => {})
  m.ch.on('presence', { event: 'join' }, (e) => m.join.push({ ...e, at: Date.now() }))
  m.ch.on('presence', { event: 'leave' }, (e) => m.leave.push({ ...e, at: Date.now() }))
  m.ch.subscribe((s) => m.statuses.push(s))
  await waitFor(() => m.statuses.includes('SUBSCRIBED'), () => `${key} SUBSCRIBED (saw ${m.statuses})`, 30000)
  m.keys = () => Object.keys(m.ch.presenceState()).sort()
  m.state = () => Object.fromEntries(Object.entries(m.ch.presenceState()).map(([k, v]) => [k, v.map(({ presence_ref, ...r }) => r)]))
  m.refs = () => Object.values(m.ch.presenceState()).flat().map((x) => x.presence_ref).sort()
  m.waitKeys = (want, ms = 15000) => waitFor(() => { try { deepEqual(m.keys(), [...want].sort()); return true } catch { return false } }, () => `${key} keys ${m.keys()} to equal ${want}`, ms)
  if (track) assertEq(await m.ch.track(meta ?? { who: key }), 'ok')
  return m
}

const leaveKeys = (m) => m.leave.map((e) => e.key).sort()

// rawMember is a vsn 1.0.0 socket that never heartbeats and tracks once.
const rawMember = async (stack, name, key, gateway) => {
  const c = await rawClient(stack, { topic: topicOf(name), gateway, key })
  c.ws.send(JSON.stringify({ topic: topicOf(name), event: 'presence', ref: '2', join_ref: '1', payload: { type: 'presence', event: 'track', payload: { who: key } } }))
  await waitFor(() => c.frames.find((f) => f.ref === '2' && f.event === 'phx_reply'), `track reply for ${key}`, 20000)
  assertEq(c.frames.find((f) => f.ref === '2' && f.event === 'phx_reply').payload.status, 'ok')
  return c
}

const sweepBoundMs = (KNOBS.leaseTTL + KNOBS.sweepEvery + 10) * 1000

export const cases = [
  {
    name: 'presence: 3 Node clients across 2 gateways see the same member list',
    stack: { serves: 2, gateways: 2 },
    async run(stack) {
      const t = 'pres-three'
      const a = await member(stack, t, 'a', { gateway: 0 })
      const b = await member(stack, t, 'b', { gateway: 1 })
      const c = await member(stack, t, 'c', { gateway: 0, meta: { who: 'c', nested: { u: '🚀' } } })
      for (const m of [a, b, c]) await m.waitKeys(['a', 'b', 'c'])
      const want = { a: [{ who: 'a' }], b: [{ who: 'b' }], c: [{ who: 'c', nested: { u: '🚀' } }] }
      for (const m of [a, b, c]) deepEqual(m.state(), want)
      deepEqual(a.refs(), b.refs(), 'every client sees the same phx_refs')
      deepEqual(b.refs(), c.refs())
      assertEq((await presenceRows(stack)).length, 3)
      const late = await member(stack, t, 'late', { gateway: 1, track: false })
      await late.waitKeys(['a', 'b', 'c'])
      deepEqual(late.state(), want)
      assertEq(await b.ch.untrack(), 'ok')
      for (const m of [a, c, late]) await m.waitKeys(['a', 'c'])
      assertEq(leaveKeys(a).join(), 'b')
      assertEq((await presenceRows(stack)).length, 2)
    },
  },

  {
    name: 'presence: close a client, peers see leave before the heartbeat fallback',
    stack: { serves: 1, gateways: 2 },
    async run(stack) {
      const t = 'pres-close'
      const watcher = await member(stack, t, 'w', { gateway: 1, track: false })
      const gone = await member(stack, t, 'gone', { gateway: 0 })
      await watcher.waitKeys(['gone'])
      const at = Date.now()
      await gone.sb.realtime.disconnect()
      await watcher.waitKeys([], (KNOBS.heartbeat / 4) * 1000)
      assert(watcher.leave[0].at - at < (KNOBS.heartbeat / 4) * 1000, `leave took ${watcher.leave[0].at - at}ms`)
      assertEq((await presenceRows(stack)).length, 0)
    },
  },

  {
    name: 'presence: silent client leaves within the heartbeat timeout plus slack',
    stack: { serves: 1, gateways: 2 },
    async run(stack) {
      const t = 'pres-silent'
      const watcher = await member(stack, t, 'w', { gateway: 1, track: false })
      const silent = await rawMember(stack, t, 'silent', 0)
      await watcher.waitKeys(['silent'])
      await waitFor(() => silent.closedAt, 'gateway closed the silent socket', (KNOBS.heartbeat + 20) * 1000)
      const took = (watcher.leave.length ? watcher.leave[0].at : Date.now()) - silent.openedAt
      await watcher.waitKeys([], 5000)
      const leftAfter = (watcher.leave[0].at - silent.openedAt) / 1000
      assert(leftAfter >= KNOBS.heartbeat - 1 && leftAfter <= KNOBS.heartbeat + 15, `leave after ${leftAfter}s, took ${took}`)
      assertEq((await presenceRows(stack)).length, 0)
      console.log(`       silent member left after ${leftAfter.toFixed(1)}s`)
    },
  },

  {
    name: 'presence: kill -9 gateway A, its members leave for B clients within lease TTL plus sweep',
    stack: { serves: 2, gateways: 2 },
    async run(stack) {
      const t = 'pres-kill'
      const onA = []
      for (const k of ['a1', 'a2', 'a3']) onA.push(await member(stack, t, k, { gateway: 0 }))
      const onB = [await member(stack, t, 'b1', { gateway: 1 }), await member(stack, t, 'b2', { gateway: 1 })]
      for (const m of onB) await m.waitKeys(['a1', 'a2', 'a3', 'b1', 'b2'])
      assertEq((await presenceRows(stack)).length, 5)
      await stack.kill('gw0')
      const killedAt = Date.now()
      await waitFor(() => onB.every((m) => leaveKeys(m).filter((k) => k.startsWith('a')).length >= 3), () => `B leaves ${onB.map(leaveKeys)}`, sweepBoundMs)
      const took = (Date.now() - killedAt) / 1000
      assert(took * 1000 <= sweepBoundMs, `leaves took ${took}s`)
      for (const m of onB) {
        await m.waitKeys(['b1', 'b2'], 3000)
        assertEq(leaveKeys(m).filter((k) => k.startsWith('a')).join(), 'a1,a2,a3', 'one leave per dead member')
      }
      assertEq((await presenceRows(stack, `key LIKE 'a%'`)).length, 0)
      console.log(`       dead gateway members left ${took.toFixed(1)}s after kill`)
    },
  },

  {
    name: 'presence: restart gateway A with same id, stale members gone well before lease expiry',
    stack: { serves: 1, gateways: 2 },
    async run(stack) {
      const t = 'pres-restart'
      for (const k of ['a1', 'a2']) await member(stack, t, k, { gateway: 0 })
      const obs = await member(stack, t, 'obs', { gateway: 1, track: false })
      await obs.waitKeys(['a1', 'a2'])
      const at = Date.now()
      await stack.restart('gw0')
      await waitFor(() => leaveKeys(obs).filter((k) => k.startsWith('a')).length >= 2, () => `leaves ${leaveKeys(obs)}`, KNOBS.leaseTTL * 1000)
      const took = (Date.now() - at) / 1000
      assert(took < KNOBS.leaseTTL / 3, `restart plus sweep took ${took}s`)
      assertEq((await presenceRows(stack, `key LIKE 'a%'`)).length, 0)
      console.log(`       stale members gone ${took.toFixed(1)}s after restart began`)
    },
  },

  {
    name: 'presence: SIGTERM drain removes members promptly',
    stack: { serves: 1, gateways: 2, env: { INSTANCEZ_GATEWAY_DRAIN_SECONDS: '6' } },
    async run(stack) {
      const t = 'pres-drain'
      for (const k of ['a1', 'a2', 'a3']) await member(stack, t, k, { gateway: 0 })
      const obs = await member(stack, t, 'obs', { gateway: 1, track: false })
      await obs.waitKeys(['a1', 'a2', 'a3'])
      const at = Date.now()
      stack.get('gw0').child.kill('SIGTERM')
      await waitFor(() => leaveKeys(obs).length >= 3, () => `leaves ${leaveKeys(obs)}`, 6000 + 8000)
      const took = (Date.now() - at) / 1000
      assert(took <= 6 + 4, `drain leaves took ${took}s`)
      assert(took < KNOBS.leaseTTL, 'far below the lease timeout')
      await waitFor(async () => (await presenceRows(stack, `key LIKE 'a%'`)).length === 0, 'drained members presence rows removed', 5000)
      console.log(`       drained members left ${took.toFixed(1)}s after SIGTERM`)
    },
  },

  {
    name: 'presence: serve restart keeps state and tracking works after',
    stack: { serves: 1, gateways: 1 },
    async run(stack) {
      const t = 'pres-serve'
      const a = await member(stack, t, 'a')
      const b = await member(stack, t, 'b')
      await b.waitKeys(['a', 'b'])
      await stack.restart('serve0')
      assertEq((await presenceRows(stack)).length, 2, 'rows survive a serve restart')
      const late = await member(stack, t, 'late', { track: false })
      await late.waitKeys(['a', 'b'])
      assertEq(await a.ch.track({ who: 'a', after: 'restart' }), 'ok')
      await waitFor(() => late.state().a?.[0]?.after === 'restart', 'update after restart reaches peers')
      assertEq(await b.ch.untrack(), 'ok')
      await late.waitKeys(['a'])
      assertEq(await a.ch.untrack(), 'ok')
      await late.waitKeys([])
      await waitFor(async () => (await presenceRows(stack)).length === 0, 'presence rows empty', 5000)
    },
  },

  {
    name: 'presence: kill -9 one serve replica mid-track storm, state converges',
    stack: { serves: 2, gateways: 2 },
    async run(stack) {
      const t = 'pres-storm'
      const n = 24
      const members = []
      for (let i = 0; i < n; i++) members.push(await member(stack, t, `m${i}`, { gateway: i % 2, track: false }))
      const tracking = members.map(async (m, i) => {
        await sleep(i * 20)
        for (let attempt = 0; attempt < 4; attempt++) {
          if ((await m.ch.track({ who: m.key, i })) === 'ok') return
          await sleep(500)
        }
        throw new Error(`${m.key} never tracked`)
      })
      await sleep(200)
      await stack.kill('serve0')
      await Promise.all(tracking)
      await stack.restart('serve0')
      const want = members.map((m) => m.key)
      await waitFor(() => members.every((m) => { try { deepEqual(m.keys(), [...want].sort()); return true } catch { return false } }), () => `states ${members.map((m) => m.keys().length)}`, 20000)
      for (const m of members) for (const [k, metas] of Object.entries(m.state())) assertEq(metas.length, 1, `${k} has exactly one meta`)
      deepEqual(members[0].refs(), members[n - 1].refs())
      assertEq((await presenceRows(stack)).length, n)
    },
  },

  {
    name: 'presence: concurrent join and track on 2 serves and 2 gateways, 100 rounds',
    stack: { serves: 2, gateways: 2 },
    async run(stack) {
      const [ca, cb] = [await newClient(stack, { gateway: 0 }), await newClient(stack, { gateway: 1 })]
      const wait = (ch) => new Promise((resolve, reject) => {
        const timer = setTimeout(() => reject(new Error('subscribe timeout')), 20000)
        ch.subscribe((s) => s === 'SUBSCRIBED' && (clearTimeout(timer), resolve()))
      })
      const round = async (r) => {
        const topic = `pres-race-${r}`
        const a = ca.channel(topic, { config: { presence: { key: 'a' } } })
        const b = cb.channel(topic, { config: { presence: { key: 'b' } } })
        for (const ch of [a, b]) ch.on('presence', { event: 'sync' }, () => {})
        await Promise.all([wait(a).then(() => a.track({ r })), wait(b)])
        for (const [name, ch] of [['a', a], ['b', b]]) {
          await waitFor(() => ch.presenceState().a?.length === 1, () => `round ${r}: ${name} state ${JSON.stringify(ch.presenceState())}`, 10000)
          assertEq(ch.presenceState().a[0].r, r)
          assertEq(Object.keys(ch.presenceState()).length, 1)
        }
        deepEqual(a.presenceState().a[0].presence_ref, b.presenceState().a[0].presence_ref)
        await Promise.all([ca.removeChannel(a), cb.removeChannel(b)])
      }
      for (let r = 0; r < 100; r += 10) await Promise.all(Array.from({ length: 10 }, (_, i) => round(r + i)))
      await waitFor(async () => (await presenceRows(stack)).length === 0, 'all presence rows removed', 10000)
    },
  },

  {
    name: 'presence: dropped disconnect forwards, leaves arrive via lease reconciliation',
    stack: { serves: 1, gateways: 1, dropDisconnects: true },
    async run(stack) {
      const t = 'pres-lost'
      const watcher = await member(stack, t, 'w', { track: false })
      const gone = await member(stack, t, 'gone')
      await watcher.waitKeys(['gone'])
      await gone.sb.realtime.disconnect()
      await waitFor(() => stack.upstream.dropped >= 1, 'proxy dropped the disconnect forward', 10000)
      const at = Date.now()
      await sleep(3000) // the leave must stay absent for a fixed window, so there is nothing to fence on
      assertEq(watcher.leave.length, 0, 'leave must not arrive while the disconnect is lost')
      await watcher.waitKeys([], 51000)
      const took = (watcher.leave[0].at - at) / 1000
      assert(took <= 50, `reconciled after ${took}s`)
      assertEq((await presenceRows(stack)).length, 0)
      console.log(`       leave reconciled ${took.toFixed(1)}s after disconnect`)
    },
  },

  {
    name: 'presence: 500 members, state on join',
    stack: { serves: 2, gateways: 2 },
    async run(stack) {
      const t = 'pres-many'
      const n = 500
      const raws = []
      for (let i = 0; i < n; i += 50) {
        raws.push(...(await Promise.all(Array.from({ length: Math.min(50, n - i) }, (_, j) => rawMember(stack, t, `k${i + j}`, (i + j) % 2)))))
      }
      assertEq((await presenceRows(stack)).length, n)
      const started = Date.now()
      const late = await member(stack, t, 'late', { gateway: 1, track: false })
      const took = Date.now() - started
      assertEq(late.keys().length, n, 'full state on join')
      assert(took < 10000, `join with ${n} members took ${took}ms`)
      const seen = new Set(Object.values(late.state()).map((m) => m[0].who))
      assertEq(seen.size, n)
      assertEq(new Set(late.join.map((e) => e.key)).size, n, 'a join event for every key')
      for (const k of ['k0', 'k499']) assertEq(late.state()[k][0].who, k)
      raws.slice(0, 100).forEach((c) => c.ws.close())
      await waitFor(() => late.keys().length === n - 100, async () => {
        const rows = new Set((await presenceRows(stack)).map((r) => r.key))
        const stale = late.keys().filter((k) => !rows.has(k))
        return `${late.keys().length} keys left; db rows ${rows.size}; stale in client ${stale}`
      }, 20000)
      assertEq(late.leave.length, 100)
      raws.forEach((c) => c.ws.terminate())
      await waitFor(() => late.keys().length === 0, async () => {
        const out = []
        for (const n of ['gw0', 'gw1', 'serve0', 'serve1']) out.push(n + ': ' + (await stack.metrics(n)).split('\n').filter((l) => /dropped_total|send_errors|rate_limited|disconnects_total|presence/.test(l) && !l.startsWith('#')).join(' | '))
        return `${late.keys().length} left; leaves seen ${late.leave.length} joins ${late.join.length}; rows ${(await presenceRows(stack)).length}; late statuses ${late.statuses}\n` + out.join('\n')
      }, 30000)
      await waitFor(async () => (await presenceRows(stack)).length === 0, 'presence rows empty after every member closed', 10000)
      console.log(`       state of ${n} members delivered in ${took}ms`)
    },
  },
]
