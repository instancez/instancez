// Boots the realtime stack (2 serves, 2 gateways) with the realtime-chat template and serves the test page
// on the same origin, so the browser needs no CORS. Control routes under /__ctl let the spec kill gateways.
import http from 'node:http'
import net from 'node:net'
import { readFileSync } from 'node:fs'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { startStack, killAll, resetDb, PUBLISHABLE } from '../../test/e2e/realtime/procs.mjs'

const here = dirname(fileURLToPath(import.meta.url))
const repoRoot = resolve(here, '..', '..')
const port = Number(process.env.RT_PORT || 8765)
const page = readFileSync(join(here, 'fixtures', 'realtime', 'index.html'))
const sdk = readFileSync(resolve(repoRoot, 'test/e2e/realtime/node_modules/@supabase/supabase-js/dist/umd/supabase.js'))

await resetDb()
const stack = await startStack({
  serves: 2,
  gateways: 2,
  configFile: resolve(repoRoot, 'pkg/templates/catalog/realtime-chat/instancez.yaml'),
})
const frontPort = stack.front.port

const ctl = async (req, res, url) => {
  const name = url.searchParams.get('name')
  if (url.pathname === '/__ctl/ready') return res.end('ok')
  if (url.pathname === '/__ctl/info') return res.end(JSON.stringify({ key: PUBLISHABLE }))
  if (url.pathname === '/__ctl/kill') await stack.kill(name)
  else if (url.pathname === '/__ctl/restart') await stack.restart(name)
  else return res.writeHead(404).end()
  res.end('ok')
}

const server = http.createServer((req, res) => {
  const url = new URL(req.url, 'http://x')
  if (url.pathname.startsWith('/__ctl/')) return ctl(req, res, url).catch((e) => res.writeHead(500).end(String(e)))
  if (url.pathname === '/__app/') return res.writeHead(200, { 'content-type': 'text/html' }).end(page)
  if (url.pathname === '/__app/supabase.js') return res.writeHead(200, { 'content-type': 'text/javascript' }).end(sdk)
  const up = http.request({ host: '127.0.0.1', port: frontPort, method: req.method, path: req.url, headers: req.headers }, (ur) => {
    res.writeHead(ur.statusCode, ur.headers)
    ur.pipe(res)
  })
  up.on('error', () => res.writeHead(502).end())
  req.pipe(up)
})

server.on('upgrade', (req, socket, head) => {
  const up = net.connect(frontPort, '127.0.0.1', () => {
    up.write(`${req.method} ${req.url} HTTP/1.1\r\n` + req.rawHeaders.reduce((s, v, i) => s + (i % 2 ? `: ${v}\r\n` : v), '') + '\r\n')
    if (head.length) up.write(head)
    socket.pipe(up).pipe(socket)
  })
  const end = () => (socket.destroy(), up.destroy())
  up.on('error', end)
  socket.on('error', end)
  up.on('close', end)
  socket.on('close', end)
})

const shutdown = async () => {
  server.close()
  await stack.stop().catch(() => {})
  killAll()
  process.exit(0)
}
process.on('SIGTERM', shutdown)
process.on('SIGINT', shutdown)

server.listen(port, '127.0.0.1', () => console.log(`[rt-e2e] ready on ${port}`))
