import http from 'node:http'
import net from 'node:net'

const hostOf = (req) => (req.headers.host || '').toLowerCase().replace(/:\d+$/, '')
const fnv = (s) => [...s].reduce((h, c) => Math.imul(h ^ c.charCodeAt(0), 16777619) >>> 0, 2166136261)
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

// startProxy fronts `targets` ([{ port }]): round-robin HTTP, WS upgrades by x_route, Host hash or round-robin.
// route(host) may narrow the targets per request Host. Every request is logged in proxy.log.
export async function startProxy({ targets, wsTargets, route, wsHash = false, coldStartMs = 0, coldOnlyPath = null } = {}) {
  const proxy = { log: [], dropDisconnects: false, dropped: 0, coldStartMs, coldUntil: 0, port: 0 }
  let rr = 0
  const pool = (req, ws) => (ws && wsTargets ? wsTargets() : route ? route(hostOf(req)) : targets())
  const order = (list, start) => list.map((_, i) => list[(start + i) % list.length])

  const wsStart = (req, list) => {
    const x = new URL(req.url, 'http://x').searchParams.get('x_route')
    if (x !== null) return Number(x) % list.length
    return wsHash ? fnv(hostOf(req)) % list.length : rr++ % list.length
  }

  const dial = (candidates, onConnect, onFail) => {
    const [t, ...rest] = candidates
    if (!t) return onFail()
    const up = net.connect(t.port, '127.0.0.1')
    up.once('error', () => dial(rest, onConnect, onFail))
    up.once('connect', () => {
      up.removeAllListeners('error')
      onConnect(up)
    })
  }

  const server = http.createServer(async (req, res) => {
    const chunks = []
    for await (const c of req) chunks.push(c)
    const body = Buffer.concat(chunks)
    const entry = { at: new Date().toISOString(), kind: 'http', host: hostOf(req), method: req.method, path: req.url }
    proxy.log.push(entry)
    if (proxy.coldStartMs && (!coldOnlyPath || req.url.startsWith(coldOnlyPath))) {
      if (!proxy.coldUntil) proxy.coldUntil = Date.now() + proxy.coldStartMs
      await sleep(Math.max(0, proxy.coldUntil - Date.now()))
    }
    if (proxy.dropDisconnects && req.url.endsWith('/_events') && body.includes('"kind":"disconnect"')) {
      proxy.dropped++
      entry.dropped = true
      res.writeHead(200, { 'content-type': 'application/json' }).end('{"v":1}')
      return
    }
    const list = pool(req, false)
    const tryNext = (candidates) => {
      const [t, ...rest] = candidates
      if (!t) return res.writeHead(502).end('proxy: no upstream')
      entry.target = t.port
      const up = http.request({ host: '127.0.0.1', port: t.port, method: req.method, path: req.url, headers: req.headers, agent: false }, (ur) => {
        entry.status = ur.statusCode
        res.writeHead(ur.statusCode, ur.headers)
        ur.pipe(res)
      })
      up.once('error', (err) => (err.code === 'ECONNREFUSED' || err.code === 'ECONNRESET') && !res.headersSent ? tryNext(rest) : res.destroy())
      up.end(body)
    }
    tryNext(order(list, rr++ % Math.max(1, list.length)))
  })

  server.on('upgrade', (req, socket, head) => {
    proxy.log.push({ at: new Date().toISOString(), kind: 'ws', host: hostOf(req), path: req.url })
    const list = pool(req, true)
    if (!list.length) return socket.end('HTTP/1.1 502 Bad Gateway\r\n\r\n')
    const raw = `${req.method} ${req.url} HTTP/1.1\r\n` + req.rawHeaders.reduce((s, v, i) => s + (i % 2 ? `: ${v}\r\n` : v), '') + '\r\n'
    dial(
      order(list, wsStart(req, list)),
      (up) => {
        up.write(raw)
        if (head.length) up.write(head)
        socket.pipe(up).pipe(socket)
        const end = () => (socket.destroy(), up.destroy())
        up.on('error', end)
        socket.on('error', end)
        up.on('close', end)
        socket.on('close', end)
      },
      () => socket.end('HTTP/1.1 502 Bad Gateway\r\n\r\n'),
    )
  })

  await new Promise((r) => server.listen(0, r))
  proxy.port = server.address().port
  proxy.close = () => new Promise((r) => (server.closeAllConnections(), server.close(r)))
  return proxy
}
