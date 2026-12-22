import { newClient, derivedSecret, pausePg, unpausePg, rawClient, upgrade, SECRET, MASTER, HOST, HOST_B } from '../procs.mjs'
import { join, assert, assertEq, waitFor, sleep, metric, assertDelivered, KNOBS } from '../util.mjs'

const gwPort = (stack, i = 0) => stack.gateways[i].port
const gwUrl = (stack, i = 0) => `http://127.0.0.1:${gwPort(stack, i)}`
const subscribe = async (stack, topic, opts = {}) => {
  const sb = await newClient(stack, opts)
  const got = []
  const seen = join(sb, topic, {}, undefined, opts.changes ? (p) => got.push(p) : undefined)
  await seen.waitFor('SUBSCRIBED', 30000)
  return { sb, seen, got }
}
const writeRow = async (stack, title) => {
  const admin = await newClient(stack, { key: SECRET })
  const { data, error } = await admin.from('rt_items').insert({ title }).select().single()
  assert(!error, `REST write: ${error?.message}`)
  return data.id
}
const rowCount = async (stack, where = 'true', args = []) => (await stack.rows(where, args)).length
const waitRows = (stack, want, where, args, ms = 15000) =>
  waitFor(async () => (await rowCount(stack, where, args)) === want, async () => `${want} rows where ${where} (have ${await rowCount(stack, where, args)})`, ms)
const unableToConnect = (seen) => seen.errors.some((e) => /UnableToConnectToProject/.test(e))
const send = (url, secret, body) =>
  fetch(url, { method: 'POST', headers: { authorization: `Bearer ${secret}`, 'content-type': 'application/json' }, body: JSON.stringify({ v: 1, ...body }) })

const sweepBoundMs = (KNOBS.leaseTTL + KNOBS.sweepEvery + 10) * 1000

export const cases = [
  {
    name: '50 clients across 2 gateways, 2 serves',
    stack: { serves: 2, gateways: 2 },
    async run(stack) {
      const seen = []
      for (let i = 0; i < 50; i++) seen.push(join(await newClient(stack, { gateway: i % 2 }), `room-${i % 5}`))
      await Promise.all(seen.map((s) => s.waitFor('SUBSCRIBED', 30000)))
      await waitRows(stack, 50)
      assertEq(await rowCount(stack, `gateway_id = 'gw0'`), 25)
      assertEq(await rowCount(stack, `gateway_id = 'gw1'`), 25)
      const open = metric(await stack.metrics('gw0'), 'instancez_realtime_connections') + metric(await stack.metrics('gw1'), 'instancez_realtime_connections')
      assertEq(open, 50, 'open connections across gateways')
      const targets = new Set(stack.upstream.log.filter((e) => e.path.endsWith('/_events')).map((e) => e.target))
      assertEq(targets.size, 2, 'both serves received forwards')
      await Promise.all(stack.clients.map((c) => c.realtime.removeAllChannels()))
      await waitRows(stack, 0)
    },
  },

  {
    name: 'kill -9 gateway A, clients reconnect to B, stale rows swept within lease TTL plus sweep',
    stack: { serves: 2, gateways: 2 },
    async run(stack) {
      const seen = []
      const got = Array.from({ length: 20 }, () => [])
      for (let i = 0; i < 20; i++) seen.push(join(await newClient(stack, { gateway: i % 2 }), 'kill', {}, undefined, (p) => got[i].push(p)))
      await Promise.all(seen.map((s) => s.waitFor('SUBSCRIBED', 30000)))
      const before = await writeRow(stack, 'before-kill')
      await waitFor(() => got.every((g) => g.length >= 1), 'every client got the pre-kill change')
      got.forEach((g, i) => assertDelivered(g, [before], `client ${i} pre-kill`))
      const stale = (await stack.rows(`gateway_id = 'gw0'`)).map((r) => r.conn_id)
      assertEq(stale.length, 10)
      await stack.kill('gw0')
      const killedAt = Date.now()
      await waitFor(async () => (await rowCount(stack, `gateway_id = 'gw1'`)) === 20, 'all 20 clients rejoined on gw1', 60000)
      await waitFor(() => seen.every((s) => s.last() === 'SUBSCRIBED'), () => `clients resubscribed (${seen.map((s) => s.last())})`, 30000)
      const after = await writeRow(stack, 'after-kill')
      await waitFor(() => got.every((g) => g.some((p) => p.new.id === after)), 'every client got the post-failover change', 15000)
      got.forEach((g, i) => assertDelivered(g, [before, after], `client ${i} after failover`))
      await waitFor(async () => (await rowCount(stack, `conn_id = ANY($1)`, [stale])) === 0, 'stale gw0 rows swept', sweepBoundMs)
      const took = (Date.now() - killedAt) / 1000
      assert(took * 1000 <= sweepBoundMs, `sweep took ${took}s`)
      assertEq(await rowCount(stack), 20)
      console.log(`       stale rows swept ${took.toFixed(1)}s after kill`)
    },
  },

  {
    name: 'restart gateway with same id, old boot rows swept',
    stack: { serves: 1, gateways: 1 },
    async run(stack) {
      await subscribe(stack, 'boot', { gateway: 0 })
      const [old] = await stack.rows()
      await stack.restart('gw0')
      await waitFor(async () => {
        const rows = await stack.rows()
        return rows.length === 1 && rows[0].boot !== old.boot && rows[0].conn_id !== old.conn_id
      }, 'old boot row replaced by the rejoined client', 30000)
      const gws = (await stack.db.query('SELECT id, boot FROM realtime.gateways')).rows
      assertEq(gws.length, 1)
      assertEq(gws[0].id, 'gw0')
      assert(gws[0].boot !== old.boot, 'gateway boot must change on restart')
    },
  },

  {
    name: 'serve restart mid-session, clients keep working',
    stack: { serves: 2, gateways: 1 },
    async run(stack) {
      const c1 = await subscribe(stack, 'mid-1')
      await stack.kill('serve0')
      const c2 = await subscribe(stack, 'mid-2')
      await stack.restart('serve0')
      await stack.kill('serve1')
      const c3 = await subscribe(stack, 'mid-3')
      assertEq(c1.seen.last(), 'SUBSCRIBED', 'existing channel untouched')
      assertEq(await rowCount(stack), 3)
      await c1.sb.removeChannel(c1.seen.ch)
      await waitRows(stack, 2)
      await stack.restart('serve1')
      await c2.sb.removeChannel(c2.seen.ch)
      await c3.sb.removeChannel(c3.seen.ch)
      await waitRows(stack, 0)
    },
  },

  {
    name: 'DB failover simulation',
    stack: { serves: 1, gateways: 1, env: { INSTANCEZ_GATEWAY_FORWARD_TIMEOUT: '3s' } },
    async run(stack) {
      const before = await subscribe(stack, 'before', { changes: true })
      await stack.db.query('SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()')
      pausePg()
      const T0 = Date.now()
      let during
      try {
        during = join(await newClient(stack), 'during')
        await waitFor(() => unableToConnect(during), () => `UnableToConnectToProject (saw ${during.statuses} ${during.errors})`, 20000)
        await sleep(Math.max(0, 5000 - (Date.now() - T0))) // a minimum-duration absence window has no sentinel
        assert(!during.has('SUBSCRIBED'), 'must not subscribe while the database is paused')
      } finally {
        unpausePg()
      }
      await during.waitFor('SUBSCRIBED', 45000)
      assertEq(before.seen.last(), 'SUBSCRIBED')
      const after = await subscribe(stack, 'after', { changes: true })
      await waitRows(stack, 3)
      let id
      await waitFor(async () => {
        try {
          id = await writeRow(stack, 'post-failover')
          return true
        } catch {
          return false
        }
      }, 'REST write succeeds after the database recovers', 30000)
      await waitFor(() => before.got.length >= 1 && after.got.length >= 1, 'post-failover change reaches both subscribers')
      const fence = await writeRow(stack, 'sentinel')
      await waitFor(() => [before, after].every((s) => s.got.some((p) => p.new.id === fence)), 'sentinel reaches both subscribers')
      assertDelivered(before.got, [id, fence], 'pre-outage client')
      assertDelivered(after.got, [id, fence], 'post-outage client')
    },
  },

  {
    name: 'heartbeat timeout',
    stack: { serves: 1, gateways: 1 },
    async run(stack) {
      const c = await rawClient(stack, { topic: 'realtime:hb' })
      assertEq(await rowCount(stack), 1)
      await waitFor(() => c.closedAt, 'socket closed by heartbeat timeout', (KNOBS.heartbeat + 20) * 1000)
      const idle = (c.closedAt - c.openedAt) / 1000
      assert(idle >= KNOBS.heartbeat - 1 && idle <= KNOBS.heartbeat + 15, `closed after ${idle}s, want about ${KNOBS.heartbeat}s`)
      await waitRows(stack, 0, 'true', [], 5000)
      assert(metric(await stack.metrics('gw0'), 'instancez_realtime_disconnects_total', 'reason="heartbeat_timeout"') >= 1, 'heartbeat_timeout counted')
      console.log(`       closed after ${idle.toFixed(1)}s idle`)
    },
  },

  {
    name: 'serve down entirely',
    stack: { serves: 1, gateways: 1, env: { INSTANCEZ_GATEWAY_FORWARD_TIMEOUT: '3s' } },
    async run(stack) {
      const c1 = await subscribe(stack, 'down-1')
      const c2 = await newClient(stack)
      await join(c2, 'down-2a').waitFor('SUBSCRIBED', 30000)
      await stack.kill('serve0')
      const blocked = join(c2, 'down-2b')
      await waitFor(() => unableToConnect(blocked), () => `UnableToConnectToProject (saw ${blocked.statuses} ${blocked.errors})`, 20000)
      const fresh = join(await newClient(stack), 'down-3')
      await waitFor(() => fresh.has('CHANNEL_ERROR') || fresh.has('TIMED_OUT'), 'fresh socket refused while serve is down', 20000)
      assertEq((await fetch(`${gwUrl(stack)}/live`)).status, 200, 'gateway alive')
      assertEq((await fetch(`${gwUrl(stack)}/ready`)).status, 200, 'gateway ready')
      assertEq(c1.seen.last(), 'SUBSCRIBED', 'open socket survives serve outage')
      await stack.restart('serve0')
      await blocked.waitFor('SUBSCRIBED', 45000)
      await fresh.waitFor('SUBSCRIBED', 45000)
    },
  },

  {
    name: 'rate limits: burst of 1000 broadcasts passes',
    stack: { serves: 1, gateways: 1 },
    async run(stack) {
      const { seen } = await subscribe(stack, 'burst')
      for (let i = 0; i < 1000; i++) seen.ch.send({ type: 'broadcast', event: 'x', payload: { i } })
      await waitFor(async () => metric(await stack.metrics('gw0'), 'instancez_realtime_messages_total', 'direction="in"') >= 1000, '1000 inbound frames counted', 30000)
      const m = await stack.metrics('gw0')
      assertEq(metric(m, 'instancez_realtime_rate_limited_total'), 0, 'burst inside the bucket is not limited')
      assertEq(await rowCount(stack), 1, 'socket still joined')
    },
  },

  {
    name: 'rate limits: queue overflow and oversize payload',
    stack: { serves: 1, gateways: 1 },
    async run(stack) {
      const big = await subscribe(stack, 'big')
      big.seen.ch.send({ type: 'broadcast', event: 'x', payload: { blob: 'x'.repeat(3_072_100) } })
      await waitFor(async () => metric(await stack.metrics('gw0'), 'instancez_realtime_rate_limited_total', 'kind="payload"') >= 1, 'rate_limited_total{kind="payload"}', 15000)
      const { seen } = await subscribe(stack, 'flood')
      for (let i = 0; i < 6000; i++) seen.ch.send({ type: 'broadcast', event: 'x', payload: { i } })
      await waitFor(async () => metric(await stack.metrics('gw0'), 'instancez_realtime_rate_limited_total', 'kind="queue"') > 0, 'rate_limited_total{kind="queue"} > 0', 30000)
      const m = await stack.metrics('gw0')
      assert(metric(m, 'instancez_realtime_messages_dropped_total', 'reason="queue_full"') >= 1, 'queue_full counted')
      await waitFor(async () => metric(await stack.metrics('gw0'), 'instancez_realtime_disconnects_total', 'reason="limit"') >= 1, 'abusive socket closed with reason limit', 10000)
      assertEq((await fetch(`${gwUrl(stack)}/live`)).status, 200, 'gateway survives the burst')
      await waitFor(async () => (await rowCount(stack, `topic = 'realtime:flood'`)) === 0, 'flooding socket rows removed', 15000)
      await subscribe(stack, 'after-burst')
    },
  },

  {
    name: 'metrics endpoints',
    stack: { serves: 1, gateways: 1 },
    async run(stack) {
      await subscribe(stack, 'metrics')
      const gw = (headers) => fetch(`${gwUrl(stack)}/metrics`, { headers })
      assertEq((await gw({})).status, 401)
      assertEq((await gw({ authorization: 'Bearer wrong' })).status, 401)
      const ok = await gw({ authorization: `Bearer ${MASTER}` })
      assertEq(ok.status, 200)
      const text = await ok.text()
      assert(text.includes('# TYPE instancez_realtime_connections gauge'), 'prometheus text')
      assertEq(metric(text, 'instancez_realtime_connections'), 1)
      const serve = (headers) => fetch(`http://127.0.0.1:${stack.serves[0].port}/metrics`, { headers })
      assertEq((await serve({})).status, 401)
      assertEq((await serve({ apikey: 'inz_publishable_rte2e' })).status, 401)
      assertEq((await serve({ apikey: SECRET })).status, 200)
    },
  },

  {
    name: 'multi-replica in-process',
    stack: { serves: 2 },
    async run(stack) {
      const a = await subscribe(stack, 'shared', { gateway: 0, changes: true })
      const b = await subscribe(stack, 'shared', { gateway: 1, changes: true })
      const ids = []
      for (let i = 0; i < 6; i++) ids.push(await writeRow(stack, `peer-${i}`))
      await waitFor(() => a.got.length >= 6 && b.got.length >= 6, () => `peer changes on both replicas (${a.got.length}, ${b.got.length})`)
      ids.push(await writeRow(stack, 'sentinel'))
      await waitFor(() => a.got.length >= 7 && b.got.length >= 7, 'sentinel reaches both replicas')
      assertDelivered(a.got, ids, 'replica 0 client')
      assertDelivered(b.got, ids, 'replica 1 client')
      assertEq(a.got[0].new.title, 'peer-0')
      assertEq(a.got[0].eventType, 'INSERT')
      const rows = await stack.rows()
      assertEq(new Set(rows.map((r) => r.gateway_id)).size, 2, 'one subscription per replica hub')
      const gws = (await stack.db.query('SELECT url FROM realtime.gateways')).rows.map((r) => r.url).sort()
      assertEq(JSON.stringify(gws), JSON.stringify(stack.serves.map((s) => `http://127.0.0.1:${s.port}/realtime/v1/_send`).sort()))
      for (const s of stack.serves) {
        const m = await stack.metrics(s.name)
        assertEq(metric(m, 'instancez_realtime_send_errors_total'), 0, `${s.name} send errors`)
      }
      const url = `http://127.0.0.1:${stack.serves[1].port}/realtime/v1/_send`
      const secret = derivedSecret(HOST)
      const probe = { host: HOST, messages: [{ event: 'broadcast', data: {}, to: [{ c: 'nope', t: 'realtime:shared', j: '1' }] }] }
      const r = await send(url, secret, probe)
      assertEq(r.status, 200)
      assertEq(JSON.stringify((await r.json()).unknown), '["nope"]')
      assertEq((await send(url, 'wrong', probe)).status, 401)
      await a.sb.removeChannel(a.seen.ch)
      await b.sb.removeChannel(b.seen.ch)
      await waitRows(stack, 0)
    },
  },

  {
    name: 'multi-replica in-process without a secret',
    stack: { serves: 2, secret: false },
    async run(stack) {
      await subscribe(stack, 'shared', { gateway: 0 })
      await subscribe(stack, 'shared', { gateway: 1 })
      await waitFor(
        async () => (await Promise.all(stack.serves.map((s) => stack.metrics(s.name)))).some((m) => metric(m, 'instancez_realtime_send_errors_total', 'reason="unauthorized"') > 0),
        'send_errors_total{reason="unauthorized"}',
        15000,
      )
      assert(stack.serves.some((s) => s.log.some((l) => l.includes('INSTANCEZ_REALTIME_GATEWAY_SECRET'))), 'cross-replica error is logged')
      const r = await fetch(`http://127.0.0.1:${stack.serves[0].port}/realtime/v1/_send`, { method: 'POST', body: '{}' })
      assertEq(r.status, 404, '_send without a secret')
    },
  },

  {
    name: 'serverless cold start',
    stack: { serves: 1, gateways: 1, coldStartMs: 12000 },
    async run(stack) {
      const sb = await newClient(stack)
      const seen = join(sb, 'cold')
      await seen.waitFor('SUBSCRIBED', 45000)
      assert(seen.has('TIMED_OUT'), `expected a 10s join timeout before the rejoin (saw ${seen.statuses})`)
      await sleep(1500) // a stray rejoin has no later signal to fence on
      assertEq(await rowCount(stack, `topic = 'realtime:cold'`), 1, 'exactly one subscription row')
      assertEq(seen.last(), 'SUBSCRIBED')
    },
  },

  {
    name: 'lost disconnect',
    stack: { serves: 1, gateways: 1, dropDisconnects: true },
    async run(stack) {
      const gone = await subscribe(stack, 'lost')
      await subscribe(stack, 'kept')
      await gone.sb.realtime.disconnect()
      await waitFor(() => stack.upstream.dropped >= 1, 'gateway forwarded a disconnect that the proxy dropped', 10000)
      const closedAt = Date.now()
      await sleep(3000) // the row must survive a fixed window, so there is nothing to fence on
      assertEq(await rowCount(stack, `topic = 'realtime:lost'`), 1, 'row outlives the dropped disconnect')
      await waitFor(async () => (await rowCount(stack, `topic = 'realtime:lost'`)) === 0, 'lease reconciliation removes the row', 51000)
      const took = (Date.now() - closedAt) / 1000
      assert(took <= 50, `reconciled after ${took}s`)
      assertEq(await rowCount(stack, `topic = 'realtime:kept'`), 1, 'live channel untouched')
      console.log(`       reconciled ${took.toFixed(1)}s after disconnect`)
    },
  },

  {
    name: 'SIGTERM drain',
    stack: { serves: 1, gateways: 2, env: { INSTANCEZ_GATEWAY_DRAIN_SECONDS: '10' } },
    async run(stack) {
      const raws = []
      for (let i = 0; i < 12; i++) raws.push(await rawClient(stack, { topic: 'realtime:drain-raw', gateway: 0, key: `raw-${i}` }))
      const sbs = []
      for (let i = 0; i < 3; i++) sbs.push(await subscribe(stack, 'drain-sb', { gateway: 0 }))
      assertEq(await rowCount(stack, `gateway_id = 'gw0'`), 15)
      const rawIds = (await stack.rows(`topic = 'realtime:drain-raw'`)).map((r) => r.conn_id)
      const gw0 = stack.get('gw0')
      const termAt = Date.now()
      gw0.child.kill('SIGTERM')
      await waitFor(async () => (await fetch(`${gwUrl(stack)}/ready`)).status === 503, '/ready 503 while draining', 2000)
      const refused = await upgrade(gwPort(stack, 0), HOST)
      assertEq(refused.status, 503)
      assert(refused.body.includes('Gateway draining'), refused.body)
      await waitFor(() => raws.every((r) => r.closedAt), 'all raw sockets closed', 16000)
      const closes = raws.map((r) => (r.closedAt - termAt) / 1000).sort((a, b) => a - b)
      assert(closes[closes.length - 1] - closes[0] >= 4, `closes not spread: ${closes}`)
      assert(closes[closes.length - 1] <= 13, `drain overran: ${closes}`)
      assert(raws.every((r) => r.closeCode === 1001), `close codes ${raws.map((r) => r.closeCode)}`)
      await waitFor(async () => (await rowCount(stack, `conn_id = ANY($1)`, [rawIds])) === 0, 'drained rows removed right after close', 3000)
      assertEq((await gw0.exited).code, 0, 'gateway exit code')
      await waitFor(async () => (await rowCount(stack, `topic = 'realtime:drain-sb' AND gateway_id = 'gw1'`)) === 3, 'supabase-js clients rejoined on gw1', 45000)
      assertEq(await rowCount(stack, `gateway_id = 'gw0'`), 0)
    },
  },

  {
    name: 'SSRF Host',
    stack: { serves: 1, gateways: 1 },
    async run(stack) {
      const bad = ['169.254.169.254', '127.0.0.1:8080', 'evil.example']
      for (const host of bad) {
        const r = await upgrade(stack.front.port, host)
        assertEq(r.status, 400, `Host ${host}`)
        assert(r.body.includes('Unknown host'), `Host ${host}: ${r.body}`)
      }
      const reached = stack.upstream.log.filter((e) => e.host !== HOST)
      assertEq(reached.length, 0, `upstream saw ${JSON.stringify(reached)}`)
      assertEq((await upgrade(stack.front.port, HOST)).status, 101, 'control: allowed host upgrades')
    },
  },

  {
    name: 'foreign conn ids',
    stack: { serves: 1, gateways: 1, hostB: true },
    async run(stack) {
      await subscribe(stack, 'foreign-a')
      const b = await rawClient(stack, { topic: 'realtime:foreign', host: HOST_B })
      const [row] = await stack.rows(`topic = 'realtime:foreign'`)
      assert(row, 'host B conn joined through its own serve')
      const to = [{ c: row.conn_id, t: 'realtime:foreign', j: row.join_ref }]
      const msg = (host) => ({ host, messages: [{ event: 'broadcast', data: { event: 'x', payload: {}, type: 'broadcast' }, to }] })
      const isBroadcast = (f) => f.event === 'broadcast'
      const seenBefore = b.frames.length
      const broadcastsSince = () => b.frames.slice(seenBefore).filter(isBroadcast).length
      const r = await send(`${gwUrl(stack)}/send`, derivedSecret(HOST), msg(HOST))
      assertEq(r.status, 200)
      assertEq(JSON.stringify((await r.json()).unknown ?? []), '[]', 'a conn of another host is ignored, not reported unknown')
      assert(metric(await stack.metrics('gw0'), 'instancez_realtime_messages_dropped_total', 'reason="foreign_conn"') >= 1, 'foreign_conn counted')
      const ok = await send(`${gwUrl(stack)}/send`, derivedSecret(HOST_B), msg(HOST_B))
      assertEq(ok.status, 200)
      await waitFor(() => broadcastsSince() >= 1, 'control: host B own secret delivers', 5000)
      assertEq(broadcastsSince(), 1, 'only the control reached host B, not the foreign frame')
      b.ws.close()
    },
  },

  {
    name: 'realtime disabled',
    stack: { serves: 1, env: { INSTANCEZ_REALTIME_ENABLED: 'false' } },
    async run(stack) {
      const base = `http://127.0.0.1:${stack.serves[0].port}`
      assertEq((await fetch(`${base}/realtime/v1/websocket?apikey=inz_publishable_rte2e&vsn=2.0.0`)).status, 404)
      assertEq((await upgrade(stack.serves[0].port, HOST)).status, 404)
      const admin = await newClient(stack, { key: SECRET })
      const { error } = await admin.from('rt_items').insert({ title: 'written while disabled' })
      assert(!error, `REST write: ${error?.message}`)
      const temp = await stack.db.query(`SELECT count(*)::int AS n FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname LIKE 'pg_temp%' AND c.relkind = 'r'`)
      assertEq(temp.rows[0].n, 0, 'temp tables')
      assertEq((await stack.db.query('SELECT count(*)::int AS n FROM realtime.gateways')).rows[0].n, 0, 'no hub registered')
      const seen = join(await newClient(stack), 'off', {}, 2000)
      await waitFor(() => seen.has('TIMED_OUT') || seen.has('CHANNEL_ERROR'), 'failure status', 10000)
      assert(!seen.has('SUBSCRIBED'))
    },
  },
]

