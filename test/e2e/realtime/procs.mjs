import { spawn, execFileSync } from 'node:child_process'
import { mkdtempSync, copyFileSync, existsSync } from 'node:fs'
import { tmpdir } from 'node:os'
import net from 'node:net'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import pg from 'pg'
import http from 'node:http'
import WebSocket from 'ws'
import { createClient } from '@supabase/supabase-js'
import { startProxy } from './proxy.mjs'
import { waitFor, sleep } from './util.mjs'

const here = path.dirname(fileURLToPath(import.meta.url))
export const BIN = process.env.INZ_BIN ? path.resolve(process.env.INZ_BIN) : path.resolve(here, '../../../inz')
export const DSN = process.env.INSTANCEZ_TEST_DATABASE_URL || 'postgres://instancez:instancez@localhost:5432/instancez?sslmode=disable'
export async function resetDb() {
  const db = new pg.Client({ connectionString: DSN })
  await db.connect()
  await db.query('DROP SCHEMA IF EXISTS public, auth, storage, realtime CASCADE; CREATE SCHEMA public')
  await db.end()
}
export const PUBLISHABLE = 'inz_publishable_rte2e'
export const SECRET = 'inz_secret_rte2e'
export const MASTER = 'rte2e-gateway-master'
export const HOST = 'localhost'
export const HOST_B = 'hostb.test'

// freePorts holds all listeners open at once so the returned ports are distinct.
export const freePorts = async (n) => {
  const servers = await Promise.all(
    Array.from({ length: n }, () => new Promise((resolve, reject) => {
      const s = net.createServer()
      s.once('error', reject)
      s.listen(0, () => resolve(s))
    })),
  )
  const ports = servers.map((s) => s.address().port)
  await Promise.all(servers.map((s) => new Promise((r) => s.close(r))))
  return ports
}

export const derivedSecret = (host) =>
  execFileSync(BIN, ['gateway', 'secret', '--host', host], { env: { ...process.env, INSTANCEZ_GATEWAY_MASTER_SECRET: MASTER } })
    .toString()
    .trim()

const spawned = new Set()
export const killAll = () => [...spawned].forEach((p) => p.child?.kill('SIGKILL'))

class Proc {
  constructor(name, kind, port, args, env, cwd) {
    Object.assign(this, { name, kind, port, args, env, cwd, log: [], child: null, exited: null })
  }
  start() {
    this.exited = null
    const child = spawn(BIN, this.args, { cwd: this.cwd, env: { ...process.env, ...this.env }, stdio: ['ignore', 'pipe', 'pipe'] })
    const keep = (d) => {
      this.log.push(...d.toString().split('\n').filter(Boolean))
      if (this.log.length > 2000) this.log.splice(0, this.log.length - 2000)
    }
    child.stdout.on('data', keep)
    child.stderr.on('data', keep)
    this.exited = new Promise((r) => child.once('exit', (code, sig) => r({ code, sig })))
    this.child = child
    spawned.add(this)
  }
  async ready(ms = 30000) {
    await waitFor(
      async () => {
        if (this.child.exitCode !== null) {
          throw Object.assign(new Error(`${this.name} exited early:\n${this.log.slice(-15).join('\n')}`), { earlyExit: true })
        }
        const r = await fetch(`http://127.0.0.1:${this.port}/ready`).catch(() => null)
        return r?.status === 200
      },
      `${this.name} /ready`,
      ms,
    )
  }
  async boot(ms) {
    for (let attempt = 1; ; attempt++) {
      this.start()
      try {
        return await this.ready(ms)
      } catch (err) {
        if (!err.earlyExit || attempt >= 3) throw err
        await sleep(300)
      }
    }
  }
  async signal(sig) {
    if (this.child.exitCode !== null || this.child.signalCode) return this.exited
    this.child.kill(sig)
    return this.exited
  }
}

// startStack boots real inz serve and gateway processes behind two proxies; see test/e2e/realtime/run.mjs.
export async function startStack({
  serves = 1,
  gateways = 0,
  inProcess = gateways === 0,
  env = {},
  coldStartMs = 0,
  dropDisconnects = false,
  secret = true,
  hostB = false,
  configFile = path.join(here, 'instancez.yaml'),
} = {}) {
  const workdir = mkdtempSync(path.join(tmpdir(), 'inz-rte2e-'))
  const config = path.join(workdir, 'instancez.yaml')
  copyFileSync(configFile, config)
  if (!existsSync(BIN)) throw new Error(`inz binary not found at ${BIN}; run: go build -o inz ./cmd/inz`)

  const db = new pg.Pool({ connectionString: DSN, max: 4 })
  db.on('error', (err) => console.error('pg pool:', err.message))
  for (const t of ['realtime.subscriptions', 'realtime.gateways', 'realtime.presence']) {
    if ((await db.query('SELECT to_regclass($1) AS t', [t])).rows[0].t) await db.query(`TRUNCATE ${t} CASCADE`)
  }

  const procs = new Map()
  const serveList = []
  const gwList = []
  let serveB = null
  const upstream = await startProxy({
    route: (host) => (serveB && host === HOST_B ? [serveB] : serveList),
    coldStartMs,
    coldOnlyPath: '/realtime/v1/_events',
  })
  upstream.dropDisconnects = dropDisconnects
  const front = await startProxy({ targets: () => serveList, wsTargets: () => (gwList.length ? gwList : serveList), wsHash: gwList.length > 0 })

  const ports = await freePorts(serves + (hostB ? 1 : 0) + gateways)
  const gwPorts = ports.splice(0, gateways)
  const serveEnv = (port, host) => ({
    INSTANCEZ_DATABASE_URL: DSN,
    INSTANCEZ_PUBLISHABLE_KEY: PUBLISHABLE,
    INSTANCEZ_SECRET_KEY: SECRET,
    ...(secret ? { INSTANCEZ_REALTIME_GATEWAY_SECRET: derivedSecret(host) } : {}),
    ...(inProcess ? { INSTANCEZ_REALTIME_ADVERTISE_URL: `http://127.0.0.1:${port}` } : { INSTANCEZ_REALTIME_GATEWAY_URL: `http://localhost:${gwPorts[0]}` }),
    ...env,
  })
  const addServe = (name, host, migrate) => {
    const port = ports.shift()
    const args = ['serve', '--config', config, '--port', String(port), ...(migrate ? ['--migrate'] : [])]
    const p = new Proc(name, 'serve', port, args, serveEnv(port, host), workdir)
    procs.set(name, p)
    return p
  }

  const first = addServe('serve0', HOST, true)
  await first.boot()
  serveList.push(first)
  const rest = []
  for (let i = 1; i < serves; i++) rest.push(addServe(`serve${i}`, HOST, false))
  if (hostB) serveB = addServe('serveB', HOST_B, false)
  await Promise.all([...rest, ...(serveB ? [serveB] : [])].map((p) => p.boot()))
  serveList.push(...rest)

  for (let i = 0; i < gateways; i++) {
    const port = gwPorts[i]
    const p = new Proc(`gw${i}`, 'gateway', port, ['gateway'], {
      PORT: String(port),
      INSTANCEZ_GATEWAY_ID: `gw${i}`,
      INSTANCEZ_GATEWAY_UPSTREAM: `http://127.0.0.1:${upstream.port}`,
      INSTANCEZ_GATEWAY_MASTER_SECRET: MASTER,
      INSTANCEZ_GATEWAY_FORWARD_HOST: 'true',
      INSTANCEZ_GATEWAY_ALLOWED_HOSTS: [HOST, ...(hostB ? [HOST_B] : [])].join(','),
      INSTANCEZ_GATEWAY_ADVERTISE_URL: `http://127.0.0.1:${port}`,
      INSTANCEZ_GATEWAY_DRAIN_SECONDS: '0',
      ...env,
    }, workdir)
    procs.set(p.name, p)
    gwList.push(p)
  }
  await Promise.all(gwList.map((p) => p.boot()))

  const get = (name) => {
    const p = procs.get(name)
    if (!p) throw new Error(`unknown proc ${name}`)
    return p
  }
  const stack = {
    url: `http://${HOST}:${front.port}`,
    hosts: { a: HOST, b: HOST_B },
    db,
    front,
    upstream,
    procs,
    serves: serveList,
    gateways: gwList,
    get,
    async kill(name, signal = 'SIGKILL') {
      return get(name).signal(signal)
    },
    async restart(name) {
      const p = get(name)
      await p.signal('SIGKILL')
      await p.boot()
    },
    async metrics(name) {
      const p = get(name)
      const headers = p.kind === 'serve' ? { apikey: SECRET } : { authorization: `Bearer ${MASTER}` }
      const r = await fetch(`http://127.0.0.1:${p.port}/metrics`, { headers })
      if (!r.ok) throw new Error(`metrics ${name}: ${r.status}`)
      return r.text()
    },
    async rows(where = 'true', args = []) {
      return (await db.query(`SELECT conn_id, topic, gateway_id, boot, join_ref FROM realtime.subscriptions WHERE ${where}`, args)).rows
    },
    clients: [],
    transportLog: [],
    async stop() {
      for (const c of stack.clients.splice(0)) await c.realtime.disconnect().catch(() => {})
      await Promise.all([...procs.values()].map((p) => p.signal('SIGTERM').then(() => {})).map((pr) => Promise.race([pr, sleep(15000)])))
      await Promise.all([...procs.values()].map((p) => p.signal('SIGKILL')))
      await upstream.close()
      await front.close()
      await db.end()
    },
  }
  return stack
}

// newClient builds a supabase-js client on the stack; gateway picks the gateway or serve index for its socket.
export async function newClient(stack, { vsn, accessToken, gateway, key = PUBLISHABLE } = {}) {
  const params = gateway === undefined ? {} : { x_route: String(gateway) }
  const tag = `c${stack.clients.length}`
  const logger = (kind, msg, data) => {
    if (kind !== 'transport' && kind !== 'error') return
    stack.transportLog.push(`${new Date().toISOString()} ${tag} ${kind} ${String(msg).slice(0, 80)} ${data?.code ?? ''} ${data?.wasClean ?? ''}`)
    if (stack.transportLog.length > 400) stack.transportLog.shift()
  }
  const c = createClient(stack.url, key, {
    auth: { persistSession: false, autoRefreshToken: false },
    realtime: { params, logger, reconnectAfterMs: (tries) => { logger('transport', `reconnect try ${tries}`); return [1000, 2000, 5000, 10000][tries - 1] ?? 10000 }, ...(vsn ? { vsn } : {}) },
    ...(accessToken ? { accessToken } : {}),
  })
  stack.clients.push(c)
  return c
}

const pgContainer = () => {
  if (process.env.PG_CONTAINER) return process.env.PG_CONTAINER
  const port = new URL(DSN).port || '5432'
  const id = execFileSync('docker', ['ps', '-q', '--filter', `publish=${port}`]).toString().trim().split('\n')[0]
  if (!id) throw new Error(`no docker container publishes port ${port}; set PG_CONTAINER`)
  return id
}
export const pausePg = () => execFileSync('docker', ['pause', pgContainer()])
export const unpausePg = () => execFileSync('docker', ['unpause', pgContainer()])

// rawClient opens a vsn 1.0.0 socket with no heartbeat and joins `topic`; host overrides the Host header.
export async function rawClient(stack, { topic, host, gateway, key = '' } = {}) {
  const q = new URLSearchParams({ apikey: PUBLISHABLE, vsn: '1.0.0', ...(gateway === undefined ? {} : { x_route: String(gateway) }) })
  const u = new URL(stack.url)
  const ws = new WebSocket(`ws://127.0.0.1:${u.port}/realtime/v1/websocket?${q}`, { headers: { Host: host || `localhost:${u.port}` } })
  const c = { ws, frames: [], openedAt: 0, closedAt: 0, closeCode: null }
  ws.on('message', (d) => c.frames.push(JSON.parse(d.toString())))
  ws.on('close', (code) => ((c.closedAt = Date.now()), (c.closeCode = code)))
  ws.on('error', () => {})
  await new Promise((resolve, reject) => {
    ws.once('open', resolve)
    ws.once('error', reject)
    ws.once('unexpected-response', (_, res) => reject(new Error(`upgrade ${res.statusCode}`)))
  })
  c.openedAt = Date.now()
  const config = { broadcast: { self: false }, presence: { key }, postgres_changes: [], private: false }
  ws.send(JSON.stringify({ topic, event: 'phx_join', payload: { config }, ref: '1', join_ref: '1' }))
  const reply = await waitFor(() => c.frames.find((f) => f.event === 'phx_reply' && f.topic === topic), `join reply on ${topic}`, 20000)
  if (reply.payload.status !== 'ok') throw new Error(`join ${topic}: ${JSON.stringify(reply.payload)}`)
  return c
}

// upgrade sends a raw websocket upgrade with a chosen Host header and reports the HTTP status and body.
export const upgrade = (port, host) =>
  new Promise((resolve, reject) => {
    const req = http.request(
      { host: '127.0.0.1', port, path: `/realtime/v1/websocket?apikey=${PUBLISHABLE}&vsn=2.0.0`, headers: { Host: host, Connection: 'Upgrade', Upgrade: 'websocket', 'Sec-WebSocket-Version': '13', 'Sec-WebSocket-Key': 'dGhlIHNhbXBsZSBub25jZQ==' } },
    )
    req.on('response', (res) => {
      let body = ''
      res.on('data', (d) => (body += d))
      res.on('end', () => resolve({ status: res.statusCode, body }))
    })
    req.on('upgrade', (res, socket) => (socket.destroy(), resolve({ status: res.statusCode, body: '' })))
    req.on('error', reject)
    req.end()
  })
