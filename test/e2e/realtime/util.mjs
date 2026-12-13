export const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

export const assert = (cond, msg) => {
  if (!cond) throw new Error(msg || 'assertion failed')
}

export const assertEq = (got, want, msg) => {
  if (got !== want) throw new Error(`${msg || 'assertEq'}: got ${JSON.stringify(got)}, want ${JSON.stringify(want)}`)
}

export const waitFor = async (pred, what, ms = 15000) => {
  const end = Date.now() + ms
  for (;;) {
    const v = await pred()
    if (v) return v
    if (Date.now() > end) throw new Error(`timed out after ${ms}ms waiting for ${typeof what === 'function' ? what() : what}`)
    await sleep(50)
  }
}

// join subscribes and records every status and error message the channel sees.
export const join = (client, name, config = {}, timeout) => {
  const ch = client.channel(name, { config })
  const seen = { statuses: [], errors: [], ch }
  ch.subscribe((status, err) => {
    seen.statuses.push(status)
    if (err) seen.errors.push(err.message)
  }, timeout)
  seen.has = (s) => seen.statuses.includes(s)
  seen.last = () => seen.statuses[seen.statuses.length - 1]
  seen.waitFor = (s, ms) => waitFor(() => seen.has(s), () => `status ${s} (saw ${seen.statuses})`, ms)
  return seen
}

// metric sums every sample of `name` whose label text matches `labels` (a regexp source).
export const metric = (text, name, labels = '') => {
  const re = new RegExp(`^${name}(\\{[^}]*\\})?\\s+([0-9.eE+-]+|NaN)$`)
  let sum = 0
  for (const line of text.split('\n')) {
    const m = re.exec(line)
    if (m && new RegExp(labels).test(m[1] || '')) sum += Number(m[2])
  }
  return sum
}

import WebSocket from 'ws'
import http from 'node:http'
import { PUBLISHABLE } from './procs.mjs'

// rawClient opens a vsn 1.0.0 socket with no heartbeat and joins `topic`; host overrides the Host header.
export async function rawClient(stack, { topic, host, gateway, key = '', apikey = PUBLISHABLE } = {}) {
  const q = new URLSearchParams({ apikey, vsn: '1.0.0', ...(gateway === undefined ? {} : { x_route: String(gateway) }) })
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
  c.joined = waitFor(() => c.frames.find((f) => f.event === 'phx_reply' && f.topic === topic), `join reply on ${topic}`, 20000)
  const reply = await c.joined
  if (reply.payload.status !== 'ok') throw new Error(`join ${topic}: ${JSON.stringify(reply.payload)}`)
  return c
}

// upgrade sends a raw websocket upgrade with a chosen Host header and reports the HTTP status and body.
export const upgrade = (port, host, apikey = PUBLISHABLE) =>
  new Promise((resolve, reject) => {
    const req = http.request(
      { host: '127.0.0.1', port, path: `/realtime/v1/websocket?apikey=${apikey}&vsn=2.0.0`, headers: { Host: host, Connection: 'Upgrade', Upgrade: 'websocket', 'Sec-WebSocket-Version': '13', 'Sec-WebSocket-Key': 'dGhlIHNhbXBsZSBub25jZQ==' } },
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
