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
