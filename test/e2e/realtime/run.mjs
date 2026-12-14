// Real-process realtime e2e. Local run needs a throwaway Postgres and the inz binary:
//   docker run -d --rm --name rte2e-pg -e POSTGRES_USER=instancez -e POSTGRES_PASSWORD=instancez -e POSTGRES_DB=instancez -p 55432:5432 postgres:16
//   (cd ../../.. && go build -o inz ./cmd/inz) && INSTANCEZ_TEST_DATABASE_URL='postgres://instancez:instancez@localhost:55432/instancez?sslmode=disable' node run.mjs
// Env: INZ_BIN (default <repo>/inz), PG_CONTAINER (for docker pause), RT_E2E_ONLY (comma list of case name substrings).
import { readdirSync } from 'node:fs'
import { fileURLToPath, pathToFileURL } from 'node:url'
import path from 'node:path'
import { startStack, killAll, resetDb } from './procs.mjs'

const dir = path.join(path.dirname(fileURLToPath(import.meta.url)), 'cases')
const only = (process.env.RT_E2E_ONLY || '').split(',').filter(Boolean)
const cases = []
for (const f of readdirSync(dir).filter((f) => f.endsWith('.mjs')).sort()) {
  cases.push(...(await import(pathToFileURL(path.join(dir, f)))).cases)
}

await resetDb()
let failed = 0
for (const c of cases) {
  if (only.length && !only.some((o) => c.name.includes(o))) continue
  const started = Date.now()
  let stack
  try {
    stack = await startStack(c.stack)
    await c.run(stack)
    console.log(`  ok   ${c.name} (${((Date.now() - started) / 1000).toFixed(1)}s)`)
  } catch (err) {
    failed++
    console.error(`  FAIL ${c.name} (${((Date.now() - started) / 1000).toFixed(1)}s)\n${err?.stack || err}`)
    for (const [name, p] of stack?.procs ?? []) console.error(`--- ${name} log tail\n${p.log.slice(-12).join('\n')}`)
  } finally {
    await stack?.stop().catch((e) => console.error('stop:', e.message))
    killAll()
  }
}
console.log(failed ? `${failed} case(s) failed` : 'all cases passed')
process.exit(failed ? 1 : 0)
