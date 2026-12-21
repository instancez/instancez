import { spawn } from 'node:child_process'
import { mkdtempSync, copyFileSync, readFileSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { createClient } from '@supabase/supabase-js'
import { newClient, pausePg, unpausePg, freePorts, BIN, DSN, PUBLISHABLE, SECRET } from '../procs.mjs'
import { join, assert, assertEq, waitFor, tally, assertDelivered, assertNoDuplicates } from '../util.mjs'

const here = path.dirname(fileURLToPath(import.meta.url))

const insertAll = async (admin, prefix, count) => {
  const ids = []
  for (let i = 0; i < count; i++) {
    const { data, error } = await admin.from('rt_items').insert({ title: `${prefix}-${i}` }).select().single()
    assert(!error, `insert ${prefix}-${i}: ${error?.message}`)
    ids.push(data.id)
  }
  return ids
}

// sentinel writes one more row after an absence window and waits until every subscriber has it, so earlier strays would already be in got.
const sentinel = async (admin, subs) => {
  const [id] = await insertAll(admin, 'sentinel', 1)
  await waitFor(() => subs.every((s) => tally(s.got).has(id)), () => `sentinel ${id} reaches every subscriber`, 30000)
  return id
}

// subscribers joins n clients, spread over `spread` gateways or serves, each recording its INSERT payloads.
const subscribers = async (stack, n, spread, topic = 'changes') => {
  const subs = []
  for (let i = 0; i < n; i++) {
    const got = []
    const seen = join(await newClient(stack, { gateway: i % spread }), topic, {}, undefined, (p) => got.push(p))
    subs.push({ seen, got })
  }
  await Promise.all(subs.map((s) => s.seen.waitFor('SUBSCRIBED', 60000)))
  return subs
}

export const cases = [
  {
    name: 'changes: concurrent joins on 2 replicas then writes',
    stack: { serves: 2 },
    async run(stack) {
      const subs = await subscribers(stack, 20, 2)
      const admin = await newClient(stack, { key: SECRET })
      const ids = (await Promise.all([0, 1, 2].map((w) => insertAll(admin, `w${w}`, 10)))).flat()
      await waitFor(() => subs.every((s) => s.got.length >= 30), () => `all 20 subscribers see 30 rows (${subs.map((s) => s.got.length)})`, 30000)
      ids.push(await sentinel(admin, subs))
      subs.forEach((s, i) => assertDelivered(s.got, ids, `subscriber ${i}`))
      const sample = subs[0].got.find((p) => p.new.title === 'w1-3')
      assertEq(sample.eventType, 'INSERT')
      assertEq(sample.table, 'rt_items')
      assert(Number.isInteger(sample.new.id), 'id is decoded as a number')
    },
  },

  {
    name: 'changes: 200 subscribers across 2 gateways, 2 serves, 1000 writes from 10 writers',
    stack: { serves: 2, gateways: 2 },
    async run(stack) {
      const subs = await subscribers(stack, 200, 2, 'burst')
      const writers = await Promise.all(Array.from({ length: 10 }, () => newClient(stack, { key: SECRET })))
      const started = Date.now()
      const ids = (await Promise.all(writers.map((w, i) => insertAll(w, `burst${i}`, 100)))).flat()
      assertEq(ids.length, 1000)
      assertEq(new Set(ids).size, 1000, 'writers got distinct ids')
      await waitFor(() => subs.every((s) => s.got.length >= 1000), () => `every subscriber has 1000 (min ${Math.min(...subs.map((s) => s.got.length))})`, 120000)
      ids.push(await sentinel(writers[0], subs))
      subs.forEach((s, i) => assertDelivered(s.got, ids, `subscriber ${i}`))
      console.log(`       200 x 1000 events delivered ${((Date.now() - started) / 1000).toFixed(1)}s after first write`)
    },
  },

  {
    name: 'changes: kill -9 gateway during write burst, reconnected clients resume receiving',
    stack: { serves: 2, gateways: 2 },
    async run(stack) {
      const subs = await subscribers(stack, 20, 2, 'killburst')
      const admin = await newClient(stack, { key: SECRET })
      const written = []
      let stop = false
      const burst = (async () => {
        for (let i = 0; !stop; i++) {
          const { data } = await admin.from('rt_items').insert({ title: `kb-${i}` }).select().single()
          if (data) written.push(data.id)
        }
      })()
      await waitFor(() => written.length >= 20, 'burst started')
      await stack.kill('gw0')
      await waitFor(async () => (await stack.rows(`gateway_id = 'gw1'`)).length === 20, 'all 20 clients rejoined on gw1', 60000)
      await waitFor(() => subs.every((s) => s.seen.last() === 'SUBSCRIBED'), () => `clients resubscribed (${subs.map((s) => s.seen.last())})`, 30000)
      const resumedAt = written.length
      await waitFor(() => written.length >= resumedAt + 30, 'burst continues after rejoin')
      stop = true
      await burst
      const tail = written.slice(resumedAt + 1)
      await waitFor(() => subs.every((s) => tail.every((id) => tally(s.got).has(id))), 'every client got every post-rejoin change', 30000)
      written.push(await sentinel(admin, subs))
      subs.forEach((s, i) => {
        assertNoDuplicates(s.got, `subscriber ${i}`)
        const t = tally(s.got)
        for (const id of t.keys()) assert(written.includes(id), `subscriber ${i} got phantom id ${id}`)
      })
      const survivors = subs.filter((_, i) => i % 2 === 1)
      await waitFor(() => survivors.every((s) => s.got.length >= written.length), 'survivors catch up', 15000)
      survivors.forEach((s, i) => assertDelivered(s.got, written, `survivor ${i}`))
    },
  },

  {
    name: 'changes: DB failover simulation during writes',
    stack: { serves: 1, gateways: 1, env: { INSTANCEZ_GATEWAY_FORWARD_TIMEOUT: '3s' } },
    async run(stack) {
      const subs = await subscribers(stack, 3, 1, 'failover')
      const post = async (title) => {
        const res = await fetch(`${stack.url}/rest/v1/rt_items`, {
          method: 'POST',
          headers: { apikey: SECRET, authorization: `Bearer ${SECRET}`, 'content-type': 'application/json', prefer: 'return=representation' },
          body: JSON.stringify({ title }),
          signal: AbortSignal.timeout(8000),
        })
        if (!res.ok) throw new Error(`status ${res.status}`)
        return (await res.json())[0].id
      }
      const waitSentinel = async () => {
        const id = await post('sentinel')
        await waitFor(() => subs.every((s) => s.got.some((p) => p.new.id === id)), 'sentinel reaches every subscriber', 30000)
        return id
      }
      const okIds = [await post('pre-outage')]
      const failedTitles = []
      await stack.db.query('SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()')
      pausePg()
      try {
        for (let i = 0; i < 3; i++) {
          try {
            okIds.push(await post(`outage-${i}`))
          } catch {
            failedTitles.push(`outage-${i}`)
          }
        }
      } finally {
        unpausePg()
      }
      assert(failedTitles.length >= 1, 'writes against a paused database must fail cleanly')
      let after
      await waitFor(async () => {
        try {
          after = await post('post-recovery')
          return true
        } catch {
          return false
        }
      }, 'write succeeds after recovery', 45000)
      okIds.push(after)
      await waitFor(() => subs.every((s) => s.got.some((p) => p.new.id === after)), 'subscribers see the post-recovery write', 45000)
      okIds.push(await waitSentinel())
      const dbRows = (await stack.db.query('SELECT id::int AS id, title FROM rt_items')).rows
      subs.forEach((s, i) => {
        assertNoDuplicates(s.got, `subscriber ${i}`)
        for (const p of s.got) {
          assert(dbRows.some((r) => r.id === p.new.id && r.title === p.new.title), `subscriber ${i} got phantom event ${p.new.id} ${p.new.title}`)
        }
        assert(s.got.some((p) => p.new.id === okIds[0]), `subscriber ${i} missed the pre-outage write`)
      })
    },
  },

  {
    name: 'changes: realtime toggled off by hot reload while subscribed',
    stack: { serves: 1 },
    async run(stack) {
      const dir = mkdtempSync(path.join(tmpdir(), 'inz-rte2e-dev-'))
      const cfg = path.join(dir, 'instancez.yaml')
      copyFileSync(path.join(here, '..', 'instancez.yaml'), cfg)
      const original = readFileSync(cfg, 'utf8')
      writeFileSync(cfg, `${readFileSync(cfg, 'utf8')}  rt_other:\n    rls_enabled: false\n    realtime: true\n    fields:\n      - { name: id, type: bigserial, primary_key: true }\n      - { name: title, type: text }\n`)
      const [port] = await freePorts(1)
      const log = []
      const dev = spawn(BIN, ['dev', '--config', cfg, '--port', String(port), '--watch', '--dashboard', 'disabled', '--no-telemetry'], {
        cwd: dir,
        env: { ...process.env, INSTANCEZ_DATABASE_URL: DSN, INSTANCEZ_PUBLISHABLE_KEY: PUBLISHABLE, INSTANCEZ_SECRET_KEY: SECRET, INSTANCEZ_REALTIME_ADVERTISE_URL: `http://127.0.0.1:${port}` },
        stdio: ['ignore', 'pipe', 'pipe'],
      })
      dev.stdout.on('data', (d) => log.push(...d.toString().split('\n')))
      dev.stderr.on('data', (d) => log.push(...d.toString().split('\n')))
      try {
        await waitFor(async () => (await fetch(`http://127.0.0.1:${port}/ready`).catch(() => null))?.status === 200, () => `inz dev ready\n${log.slice(-15).join('\n')}`, 45000)
        const url = `http://127.0.0.1:${port}`
        const opts = { auth: { persistSession: false, autoRefreshToken: false } }
        const sub = createClient(url, PUBLISHABLE, opts)
        const admin = createClient(url, SECRET, opts)
        stack.clients.push(sub, admin)
        const got = []
        const seen = join(sub, 'hot', {}, undefined, (p) => got.push(p))
        await seen.waitFor('SUBSCRIBED', 30000)
        const fenced = []
        const other = sub.channel('hot-other')
        other.on('postgres_changes', { event: 'INSERT', schema: 'public', table: 'rt_other' }, (p) => fenced.push(p))
        const otherSeen = []
        other.subscribe((s) => otherSeen.push(s))
        await waitFor(() => otherSeen.includes('SUBSCRIBED'), 'fence channel SUBSCRIBED', 30000)
        const { data: first, error } = await admin.from('rt_items').insert({ title: 'while-on' }).select().single()
        assert(!error, `insert: ${error?.message}`)
        await waitFor(() => got.length === 1, 'change delivered while realtime is on')
        assertEq(got[0].new.id, first.id)

        const yaml = readFileSync(cfg, 'utf8')
        assert(yaml.includes('    realtime: true\n'), 'fixture has realtime: true on rt_items')
        writeFileSync(cfg, yaml.replace('    realtime: true\n', '    realtime: false\n'))
        await waitFor(() => log.some((l) => /config reloaded successfully/.test(l)), () => `reload applied\n${log.slice(-15).join('\n')}`, 20000)

        const { data: off, error: offErr } = await admin.from('rt_items').insert({ title: 'while-off' }).select().single()
        assert(!offErr, `REST write after reload: ${offErr?.message}`)
        assert(off.id > first.id, 'write after reload committed')
        const { error: fenceErr } = await admin.from('rt_other').insert({ title: 'fence' })
        assert(!fenceErr, `fence insert: ${fenceErr?.message}`)
        await waitFor(() => fenced.length === 1, 'fence row on the still-realtime table arrives after while-off')
        assertEq(got.length, 1, `no change delivered after realtime was turned off (${JSON.stringify(got.slice(1))})`)
        assertEq(dev.exitCode, null, 'inz dev survived the reload')
      } finally {
        // Restore the shared schema so later cases don't see rt_other as a destructive drop.
        const reloads = () => log.filter((l) => /config reloaded successfully/.test(l)).length
        const before = reloads()
        writeFileSync(cfg, original)
        await waitFor(() => reloads() > before, 'restore reload applied', 20000).catch(() => {})
        dev.kill('SIGKILL')
      }
    },
  },
]
