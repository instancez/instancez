import { deepStrictEqual } from 'node:assert/strict'
// Defaults from internal/realtime/settings.go, in seconds; overridable via exported env.
const UNIT = { ns: 1e-9, us: 1e-6, 'µs': 1e-6, 'μs': 1e-6, ms: 1e-3, s: 1, m: 60, h: 3600 }
const DURATION = /^[-+]?(?:(?:\d+(?:\.\d*)?|\.\d+)(?:ns|us|µs|μs|ms|s|m|h))+$|^[-+]?0$/
const PART = /(\d+(?:\.\d*)?|\.\d+)(ns|us|µs|μs|ms|s|m|h)/g

// knob parses a Go duration from env (process env overlaid by `env`), else returns dflt seconds.
export const knob = (env, name, dflt) => {
  const v = { ...process.env, ...env }[name]
  if (v === undefined || v === '') return dflt
  if (!DURATION.test(v)) throw new Error(`bad duration ${name}=${v}`)
  if (v.startsWith('-')) throw new Error(`negative duration ${name}=${v}`)
  let sum = 0
  for (const [, n, u] of v.matchAll(PART)) sum += Number(n) * UNIT[u]
  return sum
}

export const KNOBS = {
  leaseTTL: knob({}, 'INSTANCEZ_REALTIME_LEASE_TTL', 30),
  sweepEvery: knob({}, 'INSTANCEZ_REALTIME_SWEEP_INTERVAL', 15),
  heartbeat: knob({}, 'INSTANCEZ_GATEWAY_HEARTBEAT_TIMEOUT', 60),
}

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
    if (Date.now() > end) throw new Error(`timed out after ${ms}ms waiting for ${typeof what === 'function' ? await what() : what}`)
    await sleep(50)
  }
}

// join subscribes and records every status and error message the channel sees.
export const join = (client, name, config = {}, timeout, onChange) => {
  const ch = client.channel(name, { config })
  if (onChange) ch.on('postgres_changes', { event: 'INSERT', schema: 'public', table: 'rt_items' }, onChange)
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

// metric sums every sample of `name`; `label` is an exact `key="value"` pair that must be present.
export const metric = (text, name, label = '') => {
  const re = new RegExp(`^${name}(\\{[^}]*\\})?\\s+([0-9.eE+-]+|NaN)$`)
  const has = (labels) => !label || new RegExp(`[{,]${label.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}[,}]`).test(labels)
  let sum = 0
  for (const line of text.split('\n')) {
    const m = re.exec(line)
    if (m && has(m[1] || '')) sum += Number(m[2])
  }
  return sum
}

// tally counts how many times each row id was delivered to one subscriber.
export const tally = (got) => {
  const m = new Map()
  for (const p of got) m.set(p.new.id, (m.get(p.new.id) || 0) + 1)
  return m
}

export const assertNoDuplicates = (got, label) => {
  for (const [id, n] of tally(got)) if (n !== 1) throw new Error(`${label}: id ${id} delivered ${n} times`)
}

// assertDelivered checks every id arrived exactly once and nothing else did.
export const assertDelivered = (got, ids, label) => {
  assertNoDuplicates(got, label)
  deepStrictEqual([...tally(got).keys()].sort((a, b) => a - b), [...ids].sort((a, b) => a - b), label)
}
