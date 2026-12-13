import { spawn, execFileSync } from 'node:child_process'
import { mkdtempSync, copyFileSync, existsSync } from 'node:fs'
import { tmpdir } from 'node:os'
import net from 'node:net'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import pg from 'pg'
import { createClient } from '@supabase/supabase-js'
import { startProxy } from './proxy.mjs'
import { waitFor, sleep } from './util.mjs'

const here = path.dirname(fileURLToPath(import.meta.url))
export const BIN = process.env.INZ_BIN ? path.resolve(process.env.INZ_BIN) : path.resolve(here, '../../../inz')
export const DSN = process.env.INSTANCEZ_TEST_DATABASE_URL || 'postgres://instancez:instancez@localhost:5432/instancez?sslmode=disable'
export const PUBLISHABLE = 'inz_publishable_rte2e'
export const SECRET = 'inz_secret_rte2e'
export const MASTER = 'rte2e-gateway-master'
export const HOST = 'localhost'
export const HOST_B = 'hostb.test'

const freePort = () =>
  new Promise((resolve, reject) => {
    const s = net.createServer()
    s.listen(0, () => {
      const { port } = s.address()
      s.close(() => resolve(port))
    })
    s.on('error', reject)
  })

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
        if (this.child.exitCode !== null) throw new Error(`${this.name} exited early:\n${this.log.slice(-15).join('\n')}`)
        const r = await fetch(`http://127.0.0.1:${this.port}/ready`).catch(() => null)
        return r?.status === 200
      },
      `${this.name} /ready`,
      ms,
    )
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
} = {}) {
  const workdir = mkdtempSync(path.join(tmpdir(), 'inz-rte2e-'))
  const config = path.join(workdir, 'instancez.yaml')
  copyFileSync(path.join(here, 'instancez.yaml'), config)
  if (!existsSync(BIN)) throw new Error(`inz binary not found at ${BIN}; run: go build -o inz ./cmd/inz`)

  const db = new pg.Pool({ connectionString: DSN, max: 4 })
  await db.query('TRUNCATE realtime.subscriptions, realtime.gateways CASCADE').catch(() => {})

  const procs = new Map()
  const serveList = []
  const gwList = []
  let serveB = null
  const upstream = await startProxy({
    targets: () => serveList,
    route: (host) => (serveB && host === HOST_B ? [serveB] : serveList),
    coldStartMs,
    coldOnlyPath: '/realtime/v1/_events',
  })
  upstream.dropDisconnects = dropDisconnects
  const front = await startProxy({ targets: () => serveList, wsTargets: () => (gwList.length ? gwList : serveList), wsHash: gwList.length > 0 })

  const gwPorts = await Promise.all(Array.from({ length: gateways }, freePort))
  const serveEnv = (port, host) => ({
    INSTANCEZ_DATABASE_URL: DSN,
    INSTANCEZ_PUBLISHABLE_KEY: PUBLISHABLE,
    INSTANCEZ_SECRET_KEY: SECRET,
    ...(secret ? { INSTANCEZ_REALTIME_GATEWAY_SECRET: derivedSecret(host) } : {}),
    ...(inProcess ? { INSTANCEZ_REALTIME_ADVERTISE_URL: `http://127.0.0.1:${port}` } : { INSTANCEZ_REALTIME_GATEWAY_URL: `http://localhost:${gwPorts[0]}` }),
    ...env,
  })
  const addServe = async (name, host, migrate) => {
    const port = await freePort()
    const args = ['serve', '--config', config, '--port', String(port), ...(migrate ? ['--migrate'] : [])]
    const p = new Proc(name, 'serve', port, args, serveEnv(port, host), workdir)
    procs.set(name, p)
    p.start()
    return p
  }

  const first = await addServe('serve0', HOST, true)
  await first.ready()
  serveList.push(first)
  const rest = []
  for (let i = 1; i < serves; i++) rest.push(await addServe(`serve${i}`, HOST, false))
  if (hostB) serveB = await addServe('serveB', HOST_B, false)
  await Promise.all([...rest, ...(serveB ? [serveB] : [])].map((p) => p.ready()))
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
    p.start()
    gwList.push(p)
  }
  await Promise.all(gwList.map((p) => p.ready()))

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
    secretKey: SECRET,
    get,
    logs: (name) => get(name).log,
    async kill(name, signal = 'SIGKILL') {
      return get(name).signal(signal)
    },
    async restart(name) {
      const p = get(name)
      await p.signal('SIGKILL')
      p.start()
      await p.ready()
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
export async function newClient(stack, { vsn, accessToken, gateway, heartbeatIntervalMs, key = PUBLISHABLE } = {}) {
  const params = gateway === undefined ? {} : { x_route: String(gateway) }
  const c = createClient(stack.url, key, {
    auth: { persistSession: false, autoRefreshToken: false },
    realtime: { params, ...(vsn ? { vsn } : {}), ...(heartbeatIntervalMs ? { heartbeatIntervalMs } : {}) },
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
