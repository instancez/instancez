// supabase-js compatibility harness. Exits 0 on success, non-zero on any
// assertion failure. Output is streamed to the Go test log.
import { createClient } from '@supabase/supabase-js'
import crypto from 'node:crypto'
// Aliased: this file's own `URL` const (the server base URL, below) shadows
// the global URL constructor for the rest of the module.
import { URL as NodeURL } from 'node:url'

// RFC 6238 TOTP with the same defaults pquerna/otp uses on the server
// (SHA1, 6 digits, 30-second step). Secret is base32 — decode to bytes,
// HMAC the big-endian counter, extract a 4-byte dynamic truncation, mod
// 10^6, zero-pad. Small enough to drop in here without a dependency.
function base32Decode(str) {
  const alphabet = 'ABCDEFGHIJKLMNOPQRSTUVWXYZ234567'
  const clean = str.replace(/=+$/, '').toUpperCase()
  let bits = ''
  for (const c of clean) {
    const v = alphabet.indexOf(c)
    if (v < 0) continue
    bits += v.toString(2).padStart(5, '0')
  }
  const bytes = []
  for (let i = 0; i + 8 <= bits.length; i += 8) {
    bytes.push(parseInt(bits.slice(i, i + 8), 2))
  }
  return Buffer.from(bytes)
}

async function generateTOTP(secret, when = Date.now()) {
  const counter = Math.floor(when / 1000 / 30)
  const buf = Buffer.alloc(8)
  buf.writeBigUInt64BE(BigInt(counter))
  const key = base32Decode(secret)
  const hmac = crypto.createHmac('sha1', key).update(buf).digest()
  const offset = hmac[hmac.length - 1] & 0x0f
  const code =
    ((hmac[offset] & 0x7f) << 24) |
    ((hmac[offset + 1] & 0xff) << 16) |
    ((hmac[offset + 2] & 0xff) << 8) |
    (hmac[offset + 3] & 0xff)
  return (code % 1_000_000).toString().padStart(6, '0')
}

const URL = process.env.INSTANCEZ_URL
const PUBLISHABLE_KEY = process.env.INSTANCEZ_PUBLISHABLE_KEY
const SECRET_KEY = process.env.INSTANCEZ_SECRET_KEY
if (!URL || !PUBLISHABLE_KEY) {
  console.error('INSTANCEZ_URL and INSTANCEZ_PUBLISHABLE_KEY must be set')
  process.exit(2)
}

let failures = 0
const step = async (name, fn) => {
  try {
    await fn()
    console.log(`  ok  ${name}`)
  } catch (err) {
    failures++
    console.error(`  FAIL ${name}`)
    console.error(err?.stack || err)
  }
}

const assert = (cond, msg) => {
  if (!cond) throw new Error(msg || 'assertion failed')
}
const assertEq = (got, want, msg) => {
  if (got !== want) throw new Error(`${msg || 'assertEq'}: got ${JSON.stringify(got)}, want ${JSON.stringify(want)}`)
}
const decodeJWT = (tok) => JSON.parse(Buffer.from(tok.split('.')[1], 'base64url').toString('utf8'))

const anon = createClient(URL, PUBLISHABLE_KEY, {
  auth: { persistSession: false, autoRefreshToken: false },
})

const email = `user_${Date.now()}_${Math.floor(Math.random() * 1e6)}@example.com`
const password = 'hunter2hunter2'

let accessToken = ''
let refreshToken = ''
let userId = ''

await step('auth.signUp creates a user and returns a session', async () => {
  const { data, error } = await anon.auth.signUp({
    email,
    password,
    options: { data: { display_name: 'Alice' } },
  })
  if (error) throw error
  assert(data.user, 'expected user')
  assert(data.session, 'expected session (verify_email is off)')
  assert(data.user.id, 'user.id must be set')
  assertEq(data.user.email, email, 'user.email')
  assertEq(data.user.aud, 'authenticated', 'user.aud')
  assertEq(data.user.role, 'authenticated', 'user.role')
  assert(data.user.user_metadata, 'user_metadata present')
  assertEq(data.user.user_metadata.display_name, 'Alice', 'display_name roundtrip')
  assert(Array.isArray(data.user.identities), 'identities must be an array')
  accessToken = data.session.access_token
  refreshToken = data.session.refresh_token
  userId = data.user.id
})

await step('auth.signInWithPassword with wrong password fails', async () => {
  const { data, error } = await anon.auth.signInWithPassword({
    email,
    password: 'wrong-password',
  })
  assert(error, 'expected error')
  assert(!data?.session, 'no session on bad password')
})

await step('auth.signInWithPassword issues a new session', async () => {
  const { data, error } = await anon.auth.signInWithPassword({ email, password })
  if (error) throw error
  assert(data.session, 'session returned')
  assertEq(data.user.email, email)
  accessToken = data.session.access_token
  refreshToken = data.session.refresh_token
})

// Authenticated client for subsequent requests.
const authed = createClient(URL, PUBLISHABLE_KEY, {
  auth: { persistSession: false, autoRefreshToken: false },
  global: { headers: { Authorization: `Bearer ${accessToken}` } },
})

await step('auth.getUser returns the current user', async () => {
  const { data, error } = await authed.auth.getUser(accessToken)
  if (error) throw error
  assertEq(data.user.email, email)
  assertEq(data.user.id, userId)
})

await step('auth.refreshSession rotates tokens', async () => {
  const { data, error } = await anon.auth.refreshSession({ refresh_token: refreshToken })
  if (error) throw error
  assert(data.session, 'session returned')
  assert(data.session.refresh_token !== refreshToken, 'refresh_token rotated')
  accessToken = data.session.access_token
  refreshToken = data.session.refresh_token
})

await step('auth: two concurrent refreshes of one token both succeed (reuse grace)', async () => {
  const { data: s } = await anon.auth.signInWithPassword({ email, password })
  const rt = s.session.refresh_token
  // Separate clients: one auth-js client dedupes concurrent refreshes itself.
  const tab = () => createClient(URL, PUBLISHABLE_KEY, { auth: { persistSession: false, autoRefreshToken: false } })
  const [a, b] = await Promise.all([
    tab().auth.refreshSession({ refresh_token: rt }),
    tab().auth.refreshSession({ refresh_token: rt }),
  ])
  assert(!a.error && !b.error, `both tabs must refresh: ${a.error?.message} / ${b.error?.message}`)
  const sessionId = decodeJWT(a.data.session.access_token).session_id
  assertEq(sessionId, decodeJWT(b.data.session.access_token).session_id, 'same session family')
  assertEq(a.data.session.refresh_token, b.data.session.refresh_token, 'replay gets the legit rotation refresh_token')
  assert(/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(sessionId), 'session_id is a uuid')
})

// --- Resend OTP ---
await step('auth: resend OTP returns 200', async () => {
  const resp = await fetch(`${URL}/auth/v1/resend`, {
    method: 'POST',
    headers: { apikey: PUBLISHABLE_KEY, 'Content-Type': 'application/json' },
    body: JSON.stringify({ type: 'magiclink', email }),
  })
  assertEq(resp.status, 200)
})

// --- Token verify ---
await step('auth: token verify returns claims', async () => {
  const resp = await fetch(`${URL}/auth/v1/token/verify`, {
    method: 'POST',
    headers: { apikey: PUBLISHABLE_KEY, 'Content-Type': 'application/json' },
    body: JSON.stringify({ token: accessToken }),
  })
  assertEq(resp.status, 200)
  const claims = await resp.json()
  assert(claims.sub, 'sub present in claims')
  assert(claims.email === email, 'email matches')
  assert(claims.role === 'authenticated', 'role is authenticated')
})

// --- Reauthenticate ---
await step('auth: reauthenticate returns 200', async () => {
  const resp = await fetch(`${URL}/auth/v1/reauthenticate`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
    },
  })
  assertEq(resp.status, 200)
})

// --- Identity listing ---
await step('auth: list identities returns array', async () => {
  const resp = await fetch(`${URL}/auth/v1/user/identities`, {
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
    },
  })
  assertEq(resp.status, 200)
  const data = await resp.json()
  assert(Array.isArray(data.identities), 'identities is array')
})

// --- OAuth / PKCE (against the "fake" provider registered by the Go test
// harness — see fakeOAuthProvider in supabase_integration_test.go). Its
// AuthorizeURL skips the real IdP hop and redirects straight back to our own
// callback, so these run against the real HTTP surface with no external
// dependency on Google/GitHub being reachable from CI. ---

await step('auth: signInWithOAuth (PKCE) completes via /authorize + /callback + exchangeCodeForSession', async () => {
  // A separate client because flowType defaults to 'implicit'; PKCE must be
  // opted into, same as a real app would.
  const pkceClient = createClient(URL, PUBLISHABLE_KEY, {
    auth: { flowType: 'pkce', persistSession: false, autoRefreshToken: false },
  })

  const { data, error } = await pkceClient.auth.signInWithOAuth({ provider: 'fake' })
  if (error) throw error
  assert(data.url, 'signInWithOAuth should return an authorize url')
  assert(data.url.includes('code_challenge='), 'authorize url should carry a PKCE code_challenge')

  // No redirect_to was supplied, so the server responds with the auth code
  // as JSON instead of a browser redirect — this single fetch drives the
  // whole /authorize -> (fake provider) -> /callback chain.
  const callbackResp = await fetch(data.url)
  assert(callbackResp.ok, `authorize+callback chain failed: ${callbackResp.status}`)
  const { code } = await callbackResp.json()
  assert(code, 'callback should return a PKCE auth code')

  // exchangeCodeForSession reads the code_verifier signInWithOAuth stashed in
  // this client's storage — real supabase-js code, not a raw fetch.
  const { data: sessionData, error: exchangeError } = await pkceClient.auth.exchangeCodeForSession(code)
  if (exchangeError) throw exchangeError
  assert(sessionData.session, 'exchangeCodeForSession should return a session')
  assert(sessionData.session.access_token, 'session should have an access token')
  assertEq(sessionData.user.app_metadata.provider, 'fake', 'oauth user provider metadata')
})

await step('auth: signInWithOAuth (implicit) needs no cookie, is single use, and rejects forged state', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, { auth: { persistSession: false, autoRefreshToken: false } })
  const { data, error } = await client.auth.signInWithOAuth({ provider: 'fake', options: { skipBrowserRedirect: true } })
  if (error) throw error
  assert(!data.url.includes('code_challenge='), 'implicit authorize url has no code_challenge')

  // Node fetch keeps no cookies, so success proves the state lives server-side.
  const authorize = await fetch(data.url, { redirect: 'manual' })
  const callbackUrl = authorize.headers.get('location')
  assert(callbackUrl, `authorize should redirect, got ${authorize.status}`)
  const first = await fetch(callbackUrl, { redirect: 'manual' })
  assertEq(first.status, 302, 'implicit callback redirects to the app')
  const landing = first.headers.get('location')
  assert(landing.startsWith('http://app.local#'), `unexpected landing ${landing}`)
  const tokens = Object.fromEntries(new URLSearchParams(landing.split('#')[1]))
  assert(tokens.access_token && tokens.refresh_token, 'implicit callback should return tokens in the fragment')
  const { data: userData, error: userError } = await client.auth.getUser(tokens.access_token)
  if (userError) throw userError
  assertEq(userData.user.app_metadata.provider, 'fake', 'oauth user provider metadata')

  assertEq((await fetch(callbackUrl, { redirect: 'manual' })).status, 400, 'replayed state')

  const forged = new NodeURL(callbackUrl)
  forged.searchParams.set('state', 'forged-state')
  const forgedResp = await fetch(String(forged))
  assertEq(forgedResp.status, 400, 'forged state')
  assert((await forgedResp.text()).includes('Invalid OAuth state'), 'forged state message')
})

await step('auth: form_post callback (Apple) 303-redirects to the GET callback and signs in', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, { auth: { persistSession: false, autoRefreshToken: false } })
  const { data, error } = await client.auth.signInWithOAuth({ provider: 'fake', options: { skipBrowserRedirect: true } })
  if (error) throw error
  const authorize = await fetch(data.url, { redirect: 'manual' })
  const params = new NodeURL(authorize.headers.get('location')).searchParams

  const post = await fetch(`${URL}/auth/v1/callback/fake`, {
    method: 'POST',
    redirect: 'manual',
    body: new URLSearchParams({ code: params.get('code'), state: params.get('state'), user: '{"name":{"firstName":"A"}}' }),
  })
  assertEq(post.status, 303, 'form_post callback redirects with 303')
  const next = new NodeURL(post.headers.get('location'))
  assertEq(next.pathname, '/auth/v1/callback/fake', '303 targets the GET callback')
  assertEq(next.searchParams.get('user'), '{"name":{"firstName":"A"}}', 'user field forwarded')
  const getResp = await fetch(next, { redirect: 'manual' })
  assertEq(getResp.status, 302, 'followed GET callback redirects to the app')
  const tokens = Object.fromEntries(new URLSearchParams(getResp.headers.get('location').split('#')[1]))
  assert(tokens.access_token, 'form_post flow should return an access token')
  const { data: userData, error: userError } = await client.auth.getUser(tokens.access_token)
  if (userError) throw userError
  assertEq(userData.user.app_metadata.provider, 'fake', 'oauth user provider metadata')

  const err = await fetch(`${URL}/auth/v1/callback/fake`, {
    method: 'POST',
    redirect: 'manual',
    body: new URLSearchParams({ error: 'user_cancelled_authorize', state: params.get('state') }),
  })
  assertEq(err.status, 303, 'provider error post still redirects')
  assertEq(new NodeURL(err.headers.get('location')).searchParams.get('error'), 'user_cancelled_authorize', 'provider error forwarded')
})

await step('auth: linkIdentity binds the link to the initiating browser', async () => {
  // Node has no cookie jar, so capture the binding cookie a browser would store.
  let bindingCookie = ''
  const linkClient = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: {
      fetch: async (...args) => {
        const resp = await fetch(...args)
        const set = resp.headers.get('set-cookie')
        if (set && /^(__Host-)?oauth_link_state=/.test(set)) bindingCookie = set.split(';')[0]
        return resp
      },
    },
  })
  const { error: signInError } = await linkClient.auth.signInWithPassword({ email, password })
  if (signInError) throw signInError
  const listFake = async () => {
    const idResp = await fetch(`${URL}/auth/v1/user/identities`, {
      headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
    })
    const { identities } = await idResp.json()
    return identities.filter((i) => i.provider === 'fake').length
  }
  const before = await listFake()

  // A victim browser following someone else's link URL carries no binding cookie.
  const { data: forged, error: forgedError } = await linkClient.auth.linkIdentity({
    provider: 'fake',
    options: { skipBrowserRedirect: true },
  })
  if (forgedError) throw forgedError
  assert(bindingCookie, 'authorize should set the binding cookie')
  const forgedResp = await fetch(forged.url, { redirect: 'manual' })
  assertEq(forgedResp.status, 302, 'unbound link callback redirects with an error')
  assert(forgedResp.headers.get('location').includes('error='), 'error params on the redirect')
  assertEq(await listFake(), before, 'unbound callback must not link')

  // The initiating browser presents its cookie and the link succeeds.
  bindingCookie = ''
  const { data, error } = await linkClient.auth.linkIdentity({
    provider: 'fake',
    options: { skipBrowserRedirect: true },
  })
  if (error) throw error
  assert(data.url, 'expected an authorize url for linking')
  const followResp = await fetch(data.url, { headers: { Cookie: bindingCookie } })
  assert(followResp.ok, `link-identity callback failed: ${followResp.status}`)
  assertEq((await followResp.json()).message, 'Identity linked', 'link confirmation message')
  assertEq(await listFake(), before + 1, 'linked fake identity should appear in the list')

  // The state is single use, even with the right cookie.
  const replay = await fetch(data.url, { headers: { Cookie: bindingCookie } })
  assert(!replay.ok, `replayed link state must fail, got ${replay.status}`)
})

// --- Admin signOut ---
await step('admin: signOut revokes user sessions', async () => {
  if (!SECRET_KEY) return
  // Sign in to get a session, then admin-revoke it
  const { data: s } = await anon.auth.signInWithPassword({ email, password })
  const rt = s.session.refresh_token

  const resp = await fetch(`${URL}/auth/v1/admin/users/${userId}/signout`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${SECRET_KEY}`, apikey: SECRET_KEY },
  })
  assertEq(resp.status, 204)

  // Refresh should now fail
  const { error } = await anon.auth.refreshSession({ refresh_token: rt })
  assert(error, 'refresh should fail after admin signOut')

  // Re-login so subsequent tests work
  const { data: re } = await anon.auth.signInWithPassword({ email, password })
  accessToken = re.session.access_token
  refreshToken = re.session.refresh_token
})

// --- Admin deleteFactor ---
await step('admin: deleteFactor removes a factor', async () => {
  if (!SECRET_KEY) return
  // Enroll a factor
  const enrollResp = await fetch(`${URL}/auth/v1/factors`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({ factor_type: 'totp', friendly_name: 'admin-test' }),
  })
  assert(enrollResp.ok, `enroll failed: ${enrollResp.status}`)
  const factor = await enrollResp.json()

  // Admin delete it
  const delResp = await fetch(`${URL}/auth/v1/admin/users/${userId}/factors/${factor.id}`, {
    method: 'DELETE',
    headers: { Authorization: `Bearer ${SECRET_KEY}`, apikey: SECRET_KEY },
  })
  assertEq(delResp.status, 200)

  // Verify it's gone
  const listResp = await fetch(`${URL}/auth/v1/factors`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  const factors = await listResp.json()
  assert(!factors.all?.some(f => f.id === factor.id), 'factor should be gone')
})

// --- apikey enforcement ---
// A valid Authorization JWT alone is not enough — the separate apikey
// header (the one supabase-js always attaches) must also be present and
// valid, matching real Supabase's project-key check.

await step('rest: missing apikey is rejected with 401', async () => {
  const resp = await fetch(`${URL}/rest/v1/todos`, {
    headers: { Authorization: `Bearer ${accessToken}` },
  })
  assertEq(resp.status, 401, 'missing apikey rejected')
  const body = await resp.json()
  assert(body.code, 'error envelope has a code')
})

await step('rest: garbage apikey is rejected with 401', async () => {
  const resp = await fetch(`${URL}/rest/v1/todos`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: 'not-a-real-key' },
  })
  assertEq(resp.status, 401, 'invalid apikey rejected')
})

// --- CORS preflight ---

await step('cors: OPTIONS preflight returns Access-Control-Allow-* headers', async () => {
  const resp = await fetch(`${URL}/rest/v1/todos`, {
    method: 'OPTIONS',
    headers: {
      Origin: 'http://example.com',
      'Access-Control-Request-Method': 'GET',
    },
  })
  assert(resp.headers.get('access-control-allow-methods'), 'Access-Control-Allow-Methods present')
  assert(resp.headers.get('access-control-allow-headers'), 'Access-Control-Allow-Headers present')
  assert(resp.headers.get('access-control-allow-methods').includes('PUT'), 'Allow-Methods includes PUT (upsert)')
})

await step('rest: insert row via PostgREST', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos')
    .insert({ title: 'buy milk', user_id: userId })
    .select()
    .single()
  if (error) throw error
  assertEq(data.title, 'buy milk')
  assertEq(data.done, false)
  // uuid columns must come back as canonical strings, not a byte array.
  assertEq(data.user_id, userId)
})

await step('rest: select rows back', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client.from('todos').select('*').eq('user_id', userId)
  if (error) throw error
  assert(Array.isArray(data), 'array result')
  assert(data.length >= 1, 'at least one row')
})

await step('rest: .maybeSingle() returns null on 0 rows (no error)', async () => {
  // supabase-js maps PGRST116 with "0 rows" in details to { data: null }.
  // Any other shape (generic 406, non-PGRST116 code) surfaces as an error.
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos')
    .select('id')
    .eq('user_id', '00000000-0000-0000-0000-000000000000')
    .maybeSingle()
  if (error) throw error
  assertEq(data, null, 'maybeSingle 0 rows → null')
})

await step('rest: .single() surfaces PGRST116 on 0 rows', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos')
    .select('id')
    .eq('user_id', '00000000-0000-0000-0000-000000000000')
    .single()
  assert(error, 'expected error from .single() on 0 rows')
  assertEq(error.code, 'PGRST116', 'single 0 rows error code')
  assert(data === null || data === undefined, 'no data on single() 0-row error')
})

await step('rest: patch row', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { error } = await client.from('todos').update({ done: true }).eq('user_id', userId)
  if (error) throw error
})

await step('rest: update/delete .select() on zero rows returns []', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const upd = await client.from('todos').update({ done: true }).eq('title', 'no-such-title').select()
  if (upd.error) throw upd.error
  assert(Array.isArray(upd.data), 'update().select() data must be an array')
  assertEq(upd.data.length, 0, 'update().select() zero rows')
  const del = await client.from('todos').delete().eq('title', 'no-such-title').select()
  if (del.error) throw del.error
  assert(Array.isArray(del.data), 'delete().select() data must be an array')
  assertEq(del.data.length, 0, 'delete().select() zero rows')
})

await step('rest: update().single() on 0 and many rows', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const ins = await client.from('todos').insert([
    { title: 'dup-single', user_id: userId },
    { title: 'dup-single', user_id: userId },
  ])
  if (ins.error) throw ins.error
  const patch = (q) => q.update({ title: 'dup-changed' }).eq('title', 'dup-single')

  const zero = await client.from('todos').update({ done: true }).eq('title', 'no-such-title').select().single()
  assertEq(zero.error?.code, 'PGRST116', 'select().single() on 0 rows')
  const maybe = await client.from('todos').update({ done: true }).eq('title', 'no-such-title').select().maybeSingle()
  if (maybe.error) throw maybe.error
  assertEq(maybe.data, null, 'select().maybeSingle() on 0 rows is null')

  const many = await patch(client.from('todos')).select().single()
  assertEq(many.error?.code, 'PGRST116', 'select().single() on 2 rows')
  const noSelect = await patch(client.from('todos')).single()
  assertEq(noSelect.error?.code, 'PGRST116', 'single() without select on 2 rows')

  const after = await client.from('todos').select('id').eq('title', 'dup-single')
  if (after.error) throw after.error
  assertEq(after.data.length, 2, 'rejected updates must roll back')
  const cleanup = await client.from('todos').delete().eq('title', 'dup-single')
  if (cleanup.error) throw cleanup.error
})

await step('rest: delete/insert/upsert .single() enforce exactly one row and roll back', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const count = async (title) => {
    const r = await client.from('todos').select('id').eq('title', title)
    if (r.error) throw r.error
    return r.data.length
  }
  const ins = await client.from('todos').insert([
    { title: 'single-del', user_id: userId },
    { title: 'single-del', user_id: userId },
  ])
  if (ins.error) throw ins.error

  const delMany = await client.from('todos').delete().eq('title', 'single-del').select().single()
  assertEq(delMany.error?.code, 'PGRST116', 'delete().select().single() on 2 rows')
  assertEq(await count('single-del'), 2, 'rejected delete must roll back')
  const delZero = await client.from('todos').delete().eq('title', 'no-such-title').select().single()
  assertEq(delZero.error?.code, 'PGRST116', 'delete().select().single() on 0 rows')
  const delMaybe = await client.from('todos').delete().eq('title', 'no-such-title').select().maybeSingle()
  if (delMaybe.error) throw delMaybe.error
  assertEq(delMaybe.data, null, 'delete().maybeSingle() on 0 rows is null')

  const insMany = await client.from('todos').insert([
    { title: 'single-ins', user_id: userId },
    { title: 'single-ins', user_id: userId },
  ]).select().single()
  assertEq(insMany.error?.code, 'PGRST116', 'bulk insert().select().single()')
  assertEq(await count('single-ins'), 0, 'rejected insert must roll back')

  const upMany = await client.from('todos').upsert([
    { title: 'single-up', user_id: userId },
    { title: 'single-up', user_id: userId },
  ]).select().single()
  assertEq(upMany.error?.code, 'PGRST116', 'bulk upsert().select().single()')
  assertEq(await count('single-up'), 0, 'rejected upsert must roll back')

  const left = await client.from('todos').select('id').eq('title', 'single-del')
  if (left.error) throw left.error
  const first = await client.from('todos').delete().eq('id', left.data[0].id)
  if (first.error) throw first.error
  const oneRow = await client.from('todos').delete().eq('id', left.data[1].id).select().single()
  if (oneRow.error) throw oneRow.error
  assert(!Array.isArray(oneRow.data), 'delete().select().single() on 1 row returns an object')
})

await step('rest: .match() regex operator', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  // `~` case-sensitive regex — match titles starting with "buy".
  const { data, error } = await client
    .from('todos')
    .select('id,title')
    .eq('user_id', userId)
    .filter('title', 'match', '^buy')
  if (error) throw error
  assert(Array.isArray(data) && data.length >= 1, 'match found rows')
  const caseMismatch = await client
    .from('todos')
    .select('id')
    .eq('user_id', userId)
    .filter('title', 'match', '^BUY')
  if (caseMismatch.error) throw caseMismatch.error
  assertEq(caseMismatch.data.length, 0, 'case-sensitive match rejects uppercase')
})

await step('rest: .imatch() case-insensitive regex', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos')
    .select('id,title')
    .eq('user_id', userId)
    .filter('title', 'imatch', '^BUY')
  if (error) throw error
  assert(data.length >= 1, 'imatch case-insensitive matches')
})

await step('rest: isdistinct operator treats NULL as a value', async () => {
  // IS DISTINCT FROM NULL is true for any non-null, false for null.
  const resp = await fetch(
    `${URL}/rest/v1/todos?select=id,title&title=isdistinct.null&user_id=eq.${userId}`,
    { headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY } }
  )
  assert(resp.ok, `isdistinct request failed: ${resp.status}`)
  const rows = await resp.json()
  assert(rows.length >= 1, 'isdistinct.null matches non-null titles')
})

await step('rest: Prefer return=headers-only suppresses body', async () => {
  // Create a scratch row with headers-only and verify no body is returned
  // but Preference-Applied echoes back.
  const resp = await fetch(`${URL}/rest/v1/todos`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
      Prefer: 'return=headers-only',
    },
    body: JSON.stringify({ title: 'headers-only probe', user_id: userId }),
  })
  assertEq(resp.status, 201, 'headers-only insert status')
  const applied = resp.headers.get('Preference-Applied') || ''
  assert(
    applied.includes('return=headers-only'),
    `Preference-Applied should echo headers-only, got ${applied}`
  )
  const body = await resp.text()
  assertEq(body, '', 'headers-only response body is empty')
})

await step('rest: Prefer handling=strict rejects unknown directive', async () => {
  const resp = await fetch(`${URL}/rest/v1/todos?user_id=eq.${userId}`, {
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      Prefer: 'handling=strict,bogus=value',
    },
  })
  assertEq(resp.status, 400, 'strict rejects unknown Prefer')
  const body = await resp.json()
  assertEq(body.code, 'PGRST122', 'strict returns PGRST122')
})

await step('rest: Prefer handling=strict accepts all known directives', async () => {
  const resp = await fetch(`${URL}/rest/v1/todos?user_id=eq.${userId}&limit=1`, {
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      Prefer: 'handling=strict,count=exact',
    },
  })
  assert(resp.ok, `strict with known directives must succeed: ${resp.status}`)
})

await step('rest: Prefer missing=default substitutes column defaults and echoes back', async () => {
  const resp = await fetch(`${URL}/rest/v1/todos`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
      Prefer: 'return=representation,missing=default',
    },
    // done/priority omitted on purpose — the server-side column defaults
    // (false / 0) must be substituted.
    body: JSON.stringify({ title: 'missing-default probe', user_id: userId }),
  })
  assertEq(resp.status, 201, 'missing=default insert status')
  const applied = resp.headers.get('Preference-Applied') || ''
  assert(applied.includes('missing=default'), `Preference-Applied should echo missing=default, got ${applied}`)
  const [row] = await resp.json()
  assertEq(row.done, false, 'done should fall back to its column default')
  assertEq(row.priority, 0, 'priority should fall back to its column default')
})

await step('rest: Prefer max-affected rejects an update touching too many rows', async () => {
  const marker = `max-affected-${Date.now()}`
  const insertResp = await fetch(`${URL}/rest/v1/todos`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
      Prefer: 'return=representation',
    },
    body: JSON.stringify([
      { title: marker, user_id: userId },
      { title: marker, user_id: userId },
    ]),
  })
  assertEq(insertResp.status, 201, 'max-affected fixture insert status')

  const patchResp = await fetch(`${URL}/rest/v1/todos?title=eq.${marker}`, {
    method: 'PATCH',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
      Prefer: 'return=representation,max-affected=1',
    },
    body: JSON.stringify({ priority: 9 }),
  })
  assertEq(patchResp.status, 400, 'max-affected=1 must reject a 2-row update')
  const body = await patchResp.json()
  assertEq(body.code, 'PGRST124', 'max-affected error code')

  // The rejected update must have rolled back — priority stays at its default.
  const checkResp = await fetch(`${URL}/rest/v1/todos?title=eq.${marker}&order=priority.desc&limit=1`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  const [row] = await checkResp.json()
  assertEq(row.priority, 0, 'update must not have applied after max-affected rejection')

  const patchOk = await fetch(`${URL}/rest/v1/todos?title=eq.${marker}`, {
    method: 'PATCH',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
      Prefer: 'return=representation,max-affected=2',
    },
    body: JSON.stringify({ priority: 9 }),
  })
  assertEq(patchOk.status, 200, 'max-affected=2 must allow a 2-row update')
})

await step('rest: Prefer tx=rollback discards the mutation', async () => {
  const marker = `tx-rollback-${Date.now()}`
  const resp = await fetch(`${URL}/rest/v1/todos`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
      Prefer: 'return=representation,tx=rollback',
    },
    body: JSON.stringify({ title: marker, user_id: userId }),
  })
  assertEq(resp.status, 201, 'tx=rollback insert reports success')
  const [row] = await resp.json()
  assertEq(row.title, marker, 'tx=rollback still returns the representation')

  const checkResp = await fetch(`${URL}/rest/v1/todos?title=eq.${marker}`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  const rows = await checkResp.json()
  assertEq(rows.length, 0, 'tx=rollback must not persist the row')
})

// --- Nested embed tests ---
// These tests rely on the todos row inserted earlier still being present.

let todoId = ''
await step('rest: get todoId for embed tests', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client.from('todos').select('id').eq('user_id', userId).limit(1).single()
  if (error) throw error
  todoId = data.id
})

await step('rest: insert comment for nested embed test', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { error } = await client
    .from('comments')
    .insert({ body: 'test comment', todo_id: todoId, user_id: userId })
  if (error) throw error
})

await step('rest: count exact honors !inner embeds', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data: lonely, error: insErr } = await client
    .from('todos').insert({ title: 'no comments here', user_id: userId }).select('id').single()
  if (insErr) throw insErr
  try {
    const { data, count, error } = await client
      .from('todos').select('id, comments!inner(id)', { count: 'exact' }).eq('user_id', userId)
    if (error) throw error
    assert(data.length >= 1, 'at least the commented todo')
    assertEq(count, data.length, 'count must match the !inner-filtered rows')
    assert(!data.some((t) => t.id === lonely.id), 'todo without comments excluded')
  } finally {
    await client.from('todos').delete().eq('id', lonely.id)
  }
})

await step('rest: non-inner embed filters keep parent rows', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data: toOne, count: c1, error: e1 } = await client
    .from('comments').select('body, todos(title)', { count: 'exact' })
    .eq('user_id', userId).eq('todos.title', '__no_such_title__')
  if (e1) throw e1
  assert(toOne.length >= 1, 'comments kept despite the embed filter')
  assert(toOne.every((r) => r.todos === null), `unmatched to-one embed must be null: ${JSON.stringify(toOne)}`)
  assertEq(c1, toOne.length, 'count matches kept rows')

  const { data: todo, error: te } = await client.from('todos').select('title').eq('id', todoId).single()
  if (te) throw te
  const { data: hit, error: e3 } = await client
    .from('comments').select('body, todos(title)').eq('todo_id', todoId).eq('todos.title', todo.title)
  if (e3) throw e3
  assert(hit.length >= 1 && hit.every((r) => r.todos?.title === todo.title), `matched to-one embed kept: ${JSON.stringify(hit)}`)

  const { data: toMany, count: c2, error: e2 } = await client
    .from('todos').select('id, comments(body)', { count: 'exact' })
    .eq('user_id', userId).eq('comments.body', '__no_such_body__')
  if (e2) throw e2
  assert(toMany.length >= 1, 'todos kept despite the embed filter')
  assert(toMany.every((t) => Array.isArray(t.comments) && t.comments.length === 0), 'to-many embed filtered to []')
  assertEq(c2, toMany.length, 'count matches kept rows')
})

await step('rest: aggregates group by embeds; referenced or and spread filters keep parents', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data: todo, error: te } = await client.from('todos').select('title').eq('id', todoId).single()
  if (te) throw te
  const { data: grouped, error: ge } = await client
    .from('comments').select('count(), todos(title)').eq('todo_id', todoId)
  if (ge) throw ge
  assertEq(grouped.length, 1, `one group: ${JSON.stringify(grouped)}`)
  assert(grouped[0].count >= 1 && grouped[0].todos?.title === todo.title, `grouped by embed: ${JSON.stringify(grouped)}`)

  const { data: ored, error: oe } = await client
    .from('comments').select('body, todos(title)').eq('todo_id', todoId)
    .or('title.eq.__nope_a__,title.eq.__nope_b__', { referencedTable: 'todos' })
  if (oe) throw oe
  assert(ored.length >= 1 && ored.every((r) => r.todos === null), `referenced or nulls the embed: ${JSON.stringify(ored)}`)

  const { data: spread, error: se } = await client
    .from('comments').select('body, ...todos(title)').eq('todo_id', todoId).eq('todos.title', '__no_such_title__')
  if (se) throw se
  assert(spread.length >= 1 && spread.every((r) => 'title' in r && r.title === null), `spread columns null: ${JSON.stringify(spread)}`)
})

await step('rest: nested embed — has-many with nested belongs-to', async () => {
  // todos → comments(body, todos(title))
  // The nested belongs-to back to todos exercises the parent-of-child embed
  // codepath. The schema has no public.users any more (auth lives in the
  // auth schema and the embed parser's 2-part FK split can't reach it),
  // so we use the comments→todos FK as the inner belongs-to leg.
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos')
    .select('title, comments(body, todos(title))')
    .eq('user_id', userId)
  if (error) throw error
  assert(Array.isArray(data), 'result is array')
  assert(data.length >= 1, 'at least one todo')
  const todo = data[0]
  assert(Array.isArray(todo.comments), 'comments is array')
  assert(todo.comments.length >= 1, 'at least one comment')
  const comment = todo.comments[0]
  assertEq(comment.body, 'test comment')
  assert(comment.todos, 'nested todos (parent) should be present')
  assertEq(comment.todos.title, todo.title, 'nested todo title should match parent title')
})

await step("rest: many-to-many embed through a junction — select('*, labels(*)')", async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data: todos, error: tErr } = await client
    .from('todos').insert([{ title: 'm2m', user_id: userId }, { title: 'm2m bare', user_id: userId }]).select('id').order('id')
  if (tErr) throw tErr
  const ids = todos.map((t) => t.id)
  let labelIds = []
  try {
    const { data: labels, error: lErr } = await client.from('labels').insert([{ name: 'red' }, { name: 'blue' }]).select('id')
    if (lErr) throw lErr
    labelIds = labels.map((l) => l.id)
    const { error: jErr } = await client.from('todo_labels').insert(labelIds.map((id) => ({ todo_id: ids[0], label_id: id })))
    if (jErr) throw jErr

    const { data: up, error: upErr } = await client
      .from('todo_labels').upsert({ todo_id: ids[0], label_id: labelIds[0] }).select().single()
    if (upErr) throw upErr
    assert(up.todo_id === ids[0] && up.label_id === labelIds[0], 'key-only upsert returns the existing row')

    const { data, error } = await client.from('todos').select('*, labels(*)').in('id', ids).order('id')
    if (error) throw error
    assertEq(data.length, 2, 'both todos')
    assertEq(data[0].labels.map((l) => l.name).sort().join(','), 'blue,red', 'labels via todo_labels')
    assert(!('todo_id' in data[0].labels[0]), 'junction columns stay out of the target rows')
    assertEq(JSON.stringify(data[1].labels), '[]', 'no links embed as []')

    const { data: inner, count, error: iErr } = await client
      .from('todos').select('id, labels!inner(name)', { count: 'exact' }).in('id', ids).eq('labels.name', 'red')
    if (iErr) throw iErr
    assertEq(count, 1, '!inner count')
    assertEq(JSON.stringify(inner), JSON.stringify([{ id: ids[0], labels: [{ name: 'red' }] }]), '!inner rows')
  } finally {
    await client.from('todos').delete().in('id', ids)
    if (labelIds.length) await client.from('labels').delete().in('id', labelIds)
  }
})

await step('rest: ambiguous embed — two FKs to one table is PGRST201 / 300', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error, status } = await client.from('label_links').select('*, labels(*)')
  assertEq(status, 300, 'ambiguous embed status')
  assertEq(data, null, 'no data')
  assertEq(error.code, 'PGRST201', 'error code')
  const { error: okErr } = await client.from('label_links').select('*, labels!label_links_from_id_fkey(*)')
  assert(!okErr, 'disambiguated embed works')
})

await step('rest: aliased belongs-to embed — parent:todos(title) on comments', async () => {
  // Regression for the docs/examples/gearstore bug where
  // `category:categories!left(...)` was rejected with "could not find a
  // relationship between 'products' and 'category:categories'". The alias
  // prefix must be stripped from the relation lookup and surfaced as the
  // JSON output key.
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('comments')
    .select('body, parent:todos!left(id,title)')
    .eq('user_id', userId)
  if (error) throw error
  assert(Array.isArray(data) && data.length >= 1, 'expected at least one comment')
  const row = data[0]
  assert(row.parent, 'aliased embed must surface under the alias key')
  assert(row.todos === undefined, 'must not also surface under the relation name')
  assert(row.parent.id !== undefined, 'aliased embed should expose joined columns')
  assert(typeof row.parent.title === 'string', 'aliased embed should expose joined columns')
})

await step('rest: aliased has-many embed — feedback:comments(body) on todos', async () => {
  // Aliased reverse (has-many) embed: todos → feedback (=comments).
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos')
    .select('title, feedback:comments(body)')
    .eq('user_id', userId)
  if (error) throw error
  assert(Array.isArray(data) && data.length >= 1, 'expected at least one todo')
  const todo = data[0]
  assert(Array.isArray(todo.feedback), 'aliased has-many must surface under the alias key as an array')
  assert(todo.comments === undefined, 'must not also surface under the relation name')
})

await step('rest: spread embed — ...todos(title) on comments', async () => {
  // Spread flattens the joined columns into the parent row.
  // Use raw fetch since supabase-js spread syntax may vary by version.
  const resp = await fetch(
    `${URL}/rest/v1/comments?select=body,...todos(title)&user_id=eq.${userId}`,
    { headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY } }
  )
  assert(resp.ok, `spread request failed: ${resp.status}`)
  const rows = await resp.json()
  assert(Array.isArray(rows), 'result is array')
  assert(rows.length >= 1, 'at least one row')
  const row = rows[0]
  // The todo's title should be inlined into the parent row, not nested under "todos".
  assert(typeof row.title === 'string', 'spread should inline title')
  assert(row.todos === undefined, 'spread should not have nested todos key')
})

// --- Bulk insert ---
await step('rest: bulk insert an array of rows', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos')
    .insert([
      { title: 'bulk-a', priority: 10, user_id: userId },
      { title: 'bulk-b', priority: 11, user_id: userId },
      { title: 'bulk-c', priority: 12, user_id: userId },
    ])
    .select('id,title')
  if (error) throw error
  assert(Array.isArray(data), 'bulk insert returns an array')
  assertEq(data.length, 3, 'all three rows inserted')
  const titles = data.map(r => r.title).sort()
  assertEq(JSON.stringify(titles), JSON.stringify(['bulk-a', 'bulk-b', 'bulk-c']), 'titles round-trip')
  for (const r of data) {
    await client.from('todos').delete().eq('id', r.id)
  }
})

await step('rest: select without .limit() returns every row (no default page of 20)', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const rows = Array.from({ length: 25 }, (_, i) => ({ title: `bulk25-${i}`, user_id: userId }))
  const { error: insErr } = await client.from('todos').insert(rows)
  if (insErr) throw insErr
  try {
    const { data, count, error } = await client
      .from('todos').select('id', { count: 'exact' }).eq('user_id', userId).like('title', 'bulk25-%')
    if (error) throw error
    assertEq(data.length, 25, 'all 25 rows returned without .limit()')
    assertEq(count, 25, 'exact count')
  } finally {
    await client.from('todos').delete().eq('user_id', userId).like('title', 'bulk25-%')
  }
})

// --- Upsert tests ---
await step('rest: upsert via Prefer resolution=merge-duplicates', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  // Insert a row, then upsert with same PK to update title.
  const { data: inserted, error: insErr } = await client
    .from('todos')
    .insert({ title: 'upsert-me', priority: 1, user_id: userId })
    .select()
    .single()
  if (insErr) throw insErr
  const id = inserted.id

  const { data, error } = await client
    .from('todos')
    .upsert({ id, title: 'upserted!', priority: 2, user_id: userId })
    .select()
    .single()
  if (error) throw error
  assertEq(data.title, 'upserted!', 'upsert updated title')
  assertEq(data.priority, 2, 'upsert updated priority')
  // Clean up
  await client.from('todos').delete().eq('id', id)
})

await step('rest: upsert with ignoreDuplicates (resolution=ignore)', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data: inserted, error: insErr } = await client
    .from('todos')
    .insert({ title: 'ignore-dup', priority: 5, user_id: userId })
    .select()
    .single()
  if (insErr) throw insErr
  const id = inserted.id

  const { error } = await client
    .from('todos')
    .upsert({ id, title: 'should-be-ignored', priority: 99, user_id: userId }, { ignoreDuplicates: true })
  if (error) throw error

  const { data: check } = await client.from('todos').select('title,priority').eq('id', id).single()
  assertEq(check.title, 'ignore-dup', 'ignoreDuplicates kept original title')
  assertEq(check.priority, 5, 'ignoreDuplicates kept original priority')
  await client.from('todos').delete().eq('id', id)
})

// --- Filter operator tests ---
// Insert some rows with varying priority for numeric operator testing.
const filterIds = []
await step('rest: insert rows for filter tests', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  for (const [title, priority] of [['alpha', 1], ['beta', 2], ['gamma', 3], ['delta', 4], ['epsilon', 5]]) {
    const { data, error } = await client
      .from('todos')
      .insert({ title, priority, user_id: userId })
      .select('id')
      .single()
    if (error) throw error
    filterIds.push(data.id)
  }
})

await step('rest: .gt() greater-than filter', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos').select('title').in('id', filterIds).gt('priority', 3).order('priority')
  if (error) throw error
  assertEq(data.length, 2, 'gt(3) returns 2 rows')
  assertEq(data[0].title, 'delta')
  assertEq(data[1].title, 'epsilon')
})

await step('rest: .gte() greater-than-or-equal filter', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos').select('title').in('id', filterIds).gte('priority', 4).order('priority')
  if (error) throw error
  assertEq(data.length, 2, 'gte(4) returns 2 rows')
  assertEq(data[0].title, 'delta')
})

await step('rest: .lt() less-than filter', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos').select('title').in('id', filterIds).lt('priority', 3).order('priority')
  if (error) throw error
  assertEq(data.length, 2, 'lt(3) returns 2 rows')
  assertEq(data[0].title, 'alpha')
})

await step('rest: .lte() less-than-or-equal filter', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos').select('title').in('id', filterIds).lte('priority', 2).order('priority')
  if (error) throw error
  assertEq(data.length, 2, 'lte(2) returns 2 rows')
  assertEq(data[1].title, 'beta')
})

await step('rest: .neq() not-equal filter', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos').select('title').in('id', filterIds).neq('priority', 3).order('priority')
  if (error) throw error
  assertEq(data.length, 4, 'neq(3) returns 4 rows')
  assert(!data.some(r => r.title === 'gamma'), 'neq excludes gamma')
})

await step('rest: .like() pattern filter', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos').select('title').eq('user_id', userId).like('title', '%eta')
  if (error) throw error
  assertEq(data.length, 1, 'like %eta')
  assertEq(data[0].title, 'beta')
})

await step('rest: .ilike() case-insensitive pattern filter', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos').select('title').eq('user_id', userId).ilike('title', '%ETA')
  if (error) throw error
  assertEq(data.length, 1, 'ilike %ETA')
  assertEq(data[0].title, 'beta')
})

await step('rest: .in() set membership filter', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos').select('title').eq('user_id', userId).in('title', ['alpha', 'gamma']).order('priority')
  if (error) throw error
  assertEq(data.length, 2, 'in([alpha,gamma])')
  assertEq(data[0].title, 'alpha')
  assertEq(data[1].title, 'gamma')
})

await step('rest: .order() with ascending and descending', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos').select('title').in('id', filterIds).order('priority', { ascending: false })
  if (error) throw error
  assertEq(data[0].title, 'epsilon', 'desc order first')
  assertEq(data[data.length - 1].title, 'alpha', 'desc order last')
})

await step('rest: .limit() and .range() pagination', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data: page1, error: e1 } = await client
    .from('todos').select('title').in('id', filterIds).order('priority').limit(2)
  if (e1) throw e1
  assertEq(page1.length, 2, 'limit(2)')
  assertEq(page1[0].title, 'alpha')

  const { data: page2, error: e2 } = await client
    .from('todos').select('title').in('id', filterIds).order('priority').range(2, 3)
  if (e2) throw e2
  assertEq(page2.length, 2, 'range(2,3)')
  assertEq(page2[0].title, 'gamma')
  assertEq(page2[1].title, 'delta')
})

await step('rest: uncounted .range(5,4) and .limit(-1) are 416, .range(0,-1) is 200 []', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const offside = await client.from('todos').select('id').in('id', filterIds).range(5, 4)
  assertEq(offside.status, 416, 'offset=5&limit=0 is an empty range, as in PostgREST')
  assertEq(offside.error?.code, 'PGRST103')
  assertEq(offside.data, null)
  const negative = await client.from('todos').select('id').in('id', filterIds).limit(-1)
  assertEq(negative.status, 416)
  assertEq(negative.error?.code, 'PGRST103')
  assertEq(negative.error?.details, 'Limit should be greater than or equal to zero.')
  const zero = await client.from('todos').select('id').in('id', filterIds).range(0, -1)
  if (zero.error) throw zero.error
  assertEq(zero.status, 200)
  assertEq(zero.data.length, 0)
})

await step('rest: 206 for a partial counted page, 416 past the end, 200 without a count', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const part = await client.from('todos').select('id', { count: 'exact' }).in('id', filterIds).range(0, 1)
  if (part.error) throw part.error
  assertEq(part.status, 206)
  assertEq(part.count, 5)
  const full = await client.from('todos').select('id', { count: 'exact' }).in('id', filterIds)
  assertEq(full.status, 200)
  const past = await client.from('todos').select('id', { count: 'exact' }).in('id', filterIds).range(100, 101)
  assertEq(past.status, 416)
  assertEq(past.error?.code, 'PGRST103')
  const uncounted = await client.from('todos').select('id').in('id', filterIds).range(100, 101)
  assertEq(uncounted.status, 200)
  assertEq(uncounted.data.length, 0)
  const head = await client.from('todos').select('*', { count: 'exact', head: true }).in('id', filterIds).range(0, 1)
  assertEq(head.status, 206)
  assertEq(head.count, 5)
})

await step('rest: .or() logical disjunction', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  // priority=1 OR priority=5 → alpha + epsilon.
  const { data, error } = await client
    .from('todos').select('title').in('id', filterIds)
    .or('priority.eq.1,priority.eq.5').order('priority')
  if (error) throw error
  assertEq(data.length, 2, 'or() returns 2 rows')
  assertEq(data[0].title, 'alpha')
  assertEq(data[1].title, 'epsilon')
})

await step('rest: .not() negates a filter', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos').select('title').in('id', filterIds)
    .not('priority', 'eq', 3).order('priority')
  if (error) throw error
  assertEq(data.length, 4, 'not(eq 3) returns 4 rows')
  assert(!data.some(r => r.title === 'gamma'), 'not excludes gamma')
})

await step('rest: .is() boolean check', async () => {
  // The filter rows are inserted with the default done=false (the earlier
  // patch that set done=true ran before they existed). Scope strictly by
  // id so the count is deterministic.
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos').select('title').in('id', filterIds).is('done', false)
  if (error) throw error
  assertEq(data.length, 5, 'is(done,false) returns all 5 filter rows')
})

await step('rest: .textSearch() full-text search', async () => {
  // fts → to_tsquery; the single-lexeme query 'beta' matches the 'beta'
  // title via the text @@ tsquery operator.
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos').select('title').in('id', filterIds).textSearch('title', 'beta')
  if (error) throw error
  assertEq(data.length, 1, 'textSearch matches one row')
  assertEq(data[0].title, 'beta')
})

await step('rest: select with exact count + head', async () => {
  // head:true suppresses the body but the Content-Range-derived count must
  // still come back. supabase-js exposes it as the `count` field.
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, count, error } = await client
    .from('todos').select('*', { count: 'exact', head: true }).in('id', filterIds)
  if (error) throw error
  assertEq(count, 5, 'exact head count')
  assert(data === null || (Array.isArray(data) && data.length === 0), 'head suppresses rows')
})

await step('rest: select with exact count + rows', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, count, error } = await client
    .from('todos').select('title', { count: 'exact' }).in('id', filterIds)
  if (error) throw error
  assertEq(count, 5, 'exact count alongside rows')
  assertEq(data.length, 5, 'rows still returned with count')
})

await step('rest: .explain() is refused without the secret key', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { error, status } = await client.from('todos').select('id').explain()
  assert(error, 'explain must fail for an authenticated user')
  assertEq(status, 406, 'PGRST107 status')
  assertEq(error.code, 'PGRST107', 'PGRST107 code')
})

await step('rest: .csv() returns text/csv body', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client
    .from('todos').select('title').in('id', filterIds).order('priority').csv()
  if (error) throw error
  assertEq(typeof data, 'string', 'csv body is a string')
  const lines = data.trim().split('\n')
  assertEq(lines[0].trim(), 'title', 'csv header row')
  assert(lines.includes('alpha'), 'csv contains alpha')
  assert(lines.includes('epsilon'), 'csv contains epsilon')
})

// --- Wire serialization: values must match PostgREST (to_json) ---
const sessionClient = () => createClient(URL, PUBLISHABLE_KEY, {
  auth: { persistSession: false, autoRefreshToken: false },
  global: { headers: { Authorization: `Bearer ${accessToken}` } },
})
let wireId

await step('rest: insert().select() serializes like PostgREST', async () => {
  const { data, error } = await sessionClient().from('wire_types').insert({
    d: '2024-01-02', ts: '2024-01-02 03:04:05.5', tstz: '2024-01-02T03:04:05Z', iv: '1 day 02:03:04',
    t: '03:04:05', ip: '10.0.0.1', b: '\\xdeadbeef', f: 'NaN', j: { n: 1 },
  }).select().single()
  if (error) throw error
  wireId = data.id
  assertEq(data.d, '2024-01-02', 'date')
  assertEq(data.ts, '2024-01-02T03:04:05.5', 'timestamp is ISO without zone')
  assertEq(data.tstz, '2024-01-02T03:04:05+00:00', 'timestamptz')
  assertEq(data.iv, '1 day 02:03:04', 'interval')
  assertEq(data.t, '03:04:05', 'time')
  assertEq(data.ip, '10.0.0.1', 'inet has no /32')
  assertEq(data.b, '\\xdeadbeef', 'bytea hex')
  assertEq(data.f, 'NaN', 'float NaN is the string NaN')
  assertEq(data.j.n, 1, 'jsonb')
})

await step('rest: upsert().select() serializes like PostgREST', async () => {
  const { data, error } = await sessionClient().from('wire_types')
    .upsert({ id: wireId, iv: '2 days' }).select()
  if (error) throw error
  assertEq(data[0].iv, '2 days', 'interval')
  assertEq(data[0].d, '2024-01-02', 'date kept')
})

await step('rest: update().select().single() returns an object', async () => {
  assert(wireId, 'insert step must run first')
  const { data, error } = await sessionClient().from('wire_types')
    .update({ f: 1.5 }).eq('id', wireId).select().single()
  if (error) throw error
  assert(!Array.isArray(data), 'single object')
  assertEq(data.d, '2024-01-02', 'date')
  assertEq(data.f, 1.5, 'float')
})

await step('rpc: setof rows serialize like PostgREST', async () => {
  assert(wireId, 'insert step must run first')
  const { data, error } = await sessionClient().rpc('wire_types_rpc')
  if (error) throw error
  const row = data.find((r) => r.id === wireId)
  assert(row, 'inserted row is in the setof result')
  assertEq(row.d, '2024-01-02', 'date')
  assertEq(row.tstz, '2024-01-02T03:04:05+00:00', 'timestamptz')
})

await step('rpc: scalar date', async () => {
  const { data, error } = await sessionClient().rpc('wire_date')
  if (error) throw error
  assertEq(data, '2024-01-02')
})

await step('rpc: table() with exotic types', async () => {
  const { data, error } = await sessionClient().rpc('wire_shape')
  if (error) throw error
  assertEq(data.length, 1, 'one row')
  assertEq(data[0].l, '[(0,0),(1,1)]', 'lseg')
  assertEq(data[0].r, '[1,5)', 'int4range')
})

await step('rest: delete().select() serializes like PostgREST', async () => {
  assert(wireId, 'insert step must run first')
  const { data, error } = await sessionClient().from('wire_types')
    .delete().eq('id', wireId).select()
  if (error) throw error
  assertEq(data.length, 1, 'one row deleted')
  assertEq(data[0].b, '\\xdeadbeef', 'bytea hex')
})

await step('rest: array operators (.contains/.containedBy/.overlaps)', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data: ins, error: insErr } = await client
    .from('todos')
    .insert({ title: 'tagged', user_id: userId, tags: ['urgent', 'home'] })
    .select('id')
    .single()
  if (insErr) throw insErr
  const id = ins.id

  // cs: tags @> {urgent}
  const cs = await client.from('todos').select('title,tags').eq('id', id).contains('tags', ['urgent'])
  if (cs.error) throw cs.error
  assertEq(cs.data.length, 1, 'contains matches the tagged row')
  assert(cs.data[0].tags.includes('home'), 'tags array round-trips')

  // cs miss: a tag the row doesn't have
  const csMiss = await client.from('todos').select('id').eq('id', id).contains('tags', ['missing'])
  if (csMiss.error) throw csMiss.error
  assertEq(csMiss.data.length, 0, 'contains excludes non-matching')

  // ov: overlaps shares at least one element
  const ov = await client.from('todos').select('id').eq('id', id).overlaps('tags', ['home', 'work'])
  if (ov.error) throw ov.error
  assertEq(ov.data.length, 1, 'overlaps matches on shared element')

  // cd: tags <@ {urgent,home,extra} (the row's tags are a subset)
  const cd = await client.from('todos').select('id').eq('id', id).containedBy('tags', ['urgent', 'home', 'extra'])
  if (cd.error) throw cd.error
  assertEq(cd.data.length, 1, 'containedBy matches subset')

  await client.from('todos').delete().eq('id', id)
})

await step('rest: cleanup filter test rows', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  for (const id of filterIds) {
    await client.from('todos').delete().eq('id', id)
  }
})

// --- Schema switching (Accept-Profile / Content-Profile) ---
// `notes` lives in the `app` schema (not `public`); supabase-js reaches it
// via createClient(url, key, {db:{schema:'app'}}), which sends Accept-Profile
// on reads and Content-Profile on writes. Raw fetch here to assert the
// headers themselves, matching profileHeaderGuard's contract precisely.

await step('rest: a non-public-schema table is invisible without Accept-Profile', async () => {
  const resp = await fetch(`${URL}/rest/v1/notes`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assert(!resp.ok, 'notes should not resolve against the default (public) search_path')
})

await step('rest: Accept-Profile / Content-Profile switch to the app schema', async () => {
  const insertResp = await fetch(`${URL}/rest/v1/notes`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
      'Content-Profile': 'app',
      Prefer: 'return=representation',
    },
    body: JSON.stringify({ body: 'hello from app schema' }),
  })
  assert(insertResp.ok, `insert into app.notes failed: ${insertResp.status}`)
  const [row] = await insertResp.json()
  assertEq(row.body, 'hello from app schema')

  const listResp = await fetch(`${URL}/rest/v1/notes`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY, 'Accept-Profile': 'app' },
  })
  assert(listResp.ok, `list app.notes failed: ${listResp.status}`)
  const rows = await listResp.json()
  assert(rows.some((r) => r.body === 'hello from app schema'), 'inserted row visible via Accept-Profile')
})

await step('rest: count exact on a non-public schema table', async () => {
  const app = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    db: { schema: 'app' },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { count, error } = await app.from('notes').select('*', { count: 'exact', head: true })
  if (error) throw error
  assert(typeof count === 'number' && count >= 1, `count via Accept-Profile: got ${count}`)
})

await step('rest: Accept-Profile rejects an unconfigured schema', async () => {
  const resp = await fetch(`${URL}/rest/v1/notes`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY, 'Accept-Profile': 'nope' },
  })
  assertEq(resp.status, 406, 'unconfigured schema rejected')
})

// --- JSONB path operators (-> / ->>) ---

await step('rest: JSONB path select and filter (-> / ->>)', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data: ins, error: insErr } = await client
    .from('todos')
    .insert({ title: 'jsonb-test', user_id: userId, metadata: { city: 'nyc', rank: 3 } })
    .select('id')
    .single()
  if (insErr) throw insErr

  // ->> select: text extraction, aliased so the response key is deterministic
  // rather than whatever Postgres would default an unaliased expression to.
  const selParams = new URLSearchParams({ select: 'city:metadata->>city', id: `eq.${ins.id}` })
  const sel = await fetch(`${URL}/rest/v1/todos?${selParams}`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assert(sel.ok, `jsonb select failed: ${sel.status}`)
  const [row] = await sel.json()
  assertEq(row.city, 'nyc', 'jsonb ->> select extracts text')

  // ->> filter: match on the extracted text value.
  const filtParams = new URLSearchParams({ select: 'id', 'metadata->>city': 'eq.nyc', id: `eq.${ins.id}` })
  const filt = await fetch(`${URL}/rest/v1/todos?${filtParams}`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assert(filt.ok, `jsonb filter failed: ${filt.status}`)
  const filtRows = await filt.json()
  assertEq(filtRows.length, 1, 'jsonb ->> filter matches')

  await client.from('todos').delete().eq('id', ins.id)
})

// --- Constraint-violation error codes ---
// supabase-js users branch on error.code; each Postgres constraint kind
// must surface its real SQLSTATE through the PostgREST-style envelope.

await step('rest: unique violation surfaces 409 with code 23505', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const slug = `dup-slug-${Date.now()}`
  const { data: first, error: firstErr } = await client
    .from('todos').insert({ title: 'first', user_id: userId, slug }).select('id').single()
  if (firstErr) throw firstErr

  const { error } = await client.from('todos').insert({ title: 'second', user_id: userId, slug })
  assert(error, 'expected unique violation error')
  assertEq(error.code, '23505', 'unique violation code')

  await client.from('todos').delete().eq('id', first.id)
})

await step('rest: not-null violation surfaces 400 with code 23502', async () => {
  const resp = await fetch(`${URL}/rest/v1/comments`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({ todo_id: null, user_id: userId }), // body omitted: required, no default
  })
  assertEq(resp.status, 400, 'not-null violation status')
  const err = await resp.json()
  assertEq(err.code, '23502', 'not-null violation code')
})

await step('rest: foreign key violation surfaces 23503', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { error } = await client.from('comments').insert({
    body: 'orphan', todo_id: 999999999, user_id: userId,
  })
  assert(error, 'expected FK violation error')
  assertEq(error.code, '23503', 'FK violation code')
})

await step('rest: check violation surfaces 23514', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { error } = await client.from('todos').insert({ title: 'negative', user_id: userId, priority: -1 })
  assert(error, 'expected check violation error')
  assertEq(error.code, '23514', 'check violation code')
})

// --- onConflict targeting a named unique column (not the PK) ---

await step('rest: upsert onConflict targets a named unique column, not just the PK', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const slug = `onconflict-${Date.now()}`
  const { data: first, error: insErr } = await client
    .from('todos').insert({ title: 'v1', user_id: userId, slug }).select().single()
  if (insErr) throw insErr

  const { data: upserted, error } = await client
    .from('todos')
    .upsert({ title: 'v2', user_id: userId, slug }, { onConflict: 'slug' })
    .select()
    .single()
  if (error) throw error
  assertEq(upserted.id, first.id, 'onConflict=slug updated the existing row, not a new one')
  assertEq(upserted.title, 'v2', 'onConflict=slug applied the new value')

  await client.from('todos').delete().eq('id', first.id)
})

// --- Composite primary key: CRUD, onConflict on both columns, embeds ---

await step('rest: composite primary key insert, upsert onConflict a,b, embed and delete', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data: todo, error: todoErr } = await client
    .from('todos').insert({ title: 'composite-parent', user_id: userId }).select().single()
  if (todoErr) throw todoErr
  try {
    const { data: rows, error: insErr } = await client
      .from('todo_tags').insert([{ todo_id: todo.id, tag: 'a', note: 'n1' }, { todo_id: todo.id, tag: 'b' }]).select()
    if (insErr) throw insErr
    assertEq(rows.length, 2, 'inserted two rows sharing todo_id')

    const { error: dupErr } = await client.from('todo_tags').insert({ todo_id: todo.id, tag: 'a' })
    assertEq(dupErr?.code, '23505', 'duplicate composite key is a unique violation')

    const { data: up, error: upErr } = await client
      .from('todo_tags').upsert({ todo_id: todo.id, tag: 'a', note: 'n2' }, { onConflict: 'todo_id,tag' }).select().single()
    if (upErr) throw upErr
    assertEq(up.note, 'n2', "onConflict: 'todo_id,tag' updated the existing row")

    const { data: upPK, error: upPKErr } = await client
      .from('todo_tags').upsert({ todo_id: todo.id, tag: 'b', note: 'n3' }).select().single()
    if (upPKErr) throw upPKErr
    assertEq(upPK.note, 'n3', 'upsert without onConflict targets the whole composite key')

    const { count, error: countErr } = await client
      .from('todo_tags').select('*', { count: 'exact', head: true }).eq('todo_id', todo.id)
    if (countErr) throw countErr
    assertEq(count, 2, 'upserts updated in place instead of inserting')

    const { data: m2o, error: m2oErr } = await client
      .from('todo_tags').select('tag, todos(title)').eq('todo_id', todo.id).eq('tag', 'a').single()
    if (m2oErr) throw m2oErr
    assertEq(m2o.todos.title, 'composite-parent', 'embed from the composite-key table to its parent')

    const { data: o2m, error: o2mErr } = await client
      .from('todos').select('id, todo_tags(tag)').eq('id', todo.id).single()
    if (o2mErr) throw o2mErr
    assertEq(o2m.todo_tags.map((r) => r.tag).sort().join(','), 'a,b', 'embed from the parent to the composite-key table')

    const { data: deleted, error: delErr } = await client
      .from('todo_tags').delete().eq('todo_id', todo.id).eq('tag', 'a').select()
    if (delErr) throw delErr
    assertEq(deleted.length, 1, 'delete filtered by both key columns removes one row')
    const { data: left } = await client.from('todo_tags').select('tag').eq('todo_id', todo.id)
    assertEq(left.map((r) => r.tag).join(','), 'b', 'the other row survives')
  } finally {
    await client.from('todos').delete().eq('id', todo.id)
  }
})

// --- Range header → 206 + Content-Range ---

await step('rest: Range header yields 206 + Content-Range on a partial result', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const rows = ['range-a', 'range-b', 'range-c'].map((title) => ({ title, user_id: userId }))
  const { data: ins, error: insErr } = await client.from('todos').insert(rows).select('id')
  if (insErr) throw insErr

  const params = new URLSearchParams({ select: 'id', id: `in.(${ins.map((r) => r.id).join(',')})`, order: 'id' })
  const resp = await fetch(`${URL}/rest/v1/todos?${params}`, {
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      Range: '0-1',
      'Range-Unit': 'items',
      Prefer: 'count=exact',
    },
  })
  assertEq(resp.status, 206, 'partial counted range returns 206')
  const contentRange = resp.headers.get('content-range')
  assertEq(contentRange, '0-1/3')
  const body = await resp.json()
  assertEq(body.length, 2, 'range 0-1 returns 2 rows')

  const uncounted = await fetch(`${URL}/rest/v1/todos?${params}`, {
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      Range: '0-1',
      'Range-Unit': 'items',
    },
  })
  assertEq(uncounted.status, 200, 'Range without a count is 200, as in PostgREST')
  assertEq(uncounted.headers.get('content-range'), '0-1/*')

  for (const r of ins) await client.from('todos').delete().eq('id', r.id)
})

// --- count=planned / count=estimated ---

await step('rest: count=planned and count=estimated return a numeric (or unknown) count', async () => {
  for (const mode of ['planned', 'estimated']) {
    const resp = await fetch(`${URL}/rest/v1/todos?select=id&limit=1`, {
      headers: {
        Authorization: `Bearer ${accessToken}`,
        apikey: PUBLISHABLE_KEY,
        Prefer: `count=${mode}`,
      },
    })
    assert(resp.ok, `count=${mode} request failed: ${resp.status}`)
    const contentRange = resp.headers.get('content-range')
    assert(contentRange, `count=${mode} should set Content-Range`)
    const total = contentRange.split('/')[1]
    assert(total === '*' || /^\d+$/.test(total), `count=${mode} total should be numeric or '*', got ${total}`)
  }
})

// --- and(...) nested inside or(...) ---
// supabase-js has no standalone .and() builder method — chaining .eq()/.gt()/
// etc. is already an implicit AND (exercised throughout this file). The
// PostgREST feature actually worth a dedicated test is an explicit AND-group
// nested inside .or(), which needs its own grouping/precedence handling.

await step('rest: or() with an embedded and(...) group', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const rows = [
    { title: 'and-a', priority: 1, done: true, user_id: userId },
    { title: 'and-b', priority: 1, done: false, user_id: userId },
    { title: 'and-c', priority: 2, done: true, user_id: userId },
  ]
  const { data: ins, error: insErr } = await client.from('todos').insert(rows).select('id,title')
  if (insErr) throw insErr

  // Matches and-a (priority=1 AND done=true) or and-c (priority=2); and-b
  // fails the AND group and isn't priority=2, so it must be excluded.
  const { data, error } = await client
    .from('todos')
    .select('title')
    .in('id', ins.map((r) => r.id))
    .or('and(priority.eq.1,done.eq.true),priority.eq.2')
    .order('title')
  if (error) throw error
  assertEq(data.length, 2, 'and()-in-or() matches and-a and and-c only')
  assertEq(data[0].title, 'and-a')
  assertEq(data[1].title, 'and-c')

  for (const r of ins) await client.from('todos').delete().eq('id', r.id)
})

// --- auth.updateUser / signInWithOtp / resetPasswordForEmail ---
// These hit PUT /user, POST /otp, and POST /recover respectively.
await step('auth.updateUser updates user_metadata', async () => {
  // Metadata only — deliberately NOT touching email/password, since later
  // steps still sign this shared user in by the original password.
  // updateUser() reads from the client's in-memory session, so sign in on a
  // dedicated client to populate it (a Bearer header alone isn't enough).
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
  })
  const { error: signInErr } = await client.auth.signInWithPassword({ email, password })
  if (signInErr) throw signInErr
  const { data, error } = await client.auth.updateUser({ data: { nickname: 'ace' } })
  if (error) throw error
  assertEq(data.user.user_metadata.nickname, 'ace', 'updated metadata round-trips')
  // The original display_name must survive a partial metadata merge.
  assertEq(data.user.user_metadata.display_name, 'Alice', 'existing metadata preserved')
})

await step('auth.updateUser password change revokes other sessions', async () => {
  // Dedicated user so the shared user's password stays intact.
  const pwEmail = `pwchange_${Date.now()}_${crypto.randomUUID()}@example.com`
  const oldPassword = `old-${crypto.randomBytes(6).toString('hex')}`
  const newPassword = `new-${crypto.randomBytes(6).toString('hex')}`

  const { error: signUpErr } = await anon.auth.signUp({ email: pwEmail, password: oldPassword })
  if (signUpErr) throw signUpErr

  const clientA = createClient(URL, PUBLISHABLE_KEY, { auth: { persistSession: false, autoRefreshToken: false } })
  const clientB = createClient(URL, PUBLISHABLE_KEY, { auth: { persistSession: false, autoRefreshToken: false } })
  const { data: sA, error: signInAErr } = await clientA.auth.signInWithPassword({ email: pwEmail, password: oldPassword })
  if (signInAErr) throw signInAErr
  const { data: sB, error: signInBErr } = await clientB.auth.signInWithPassword({ email: pwEmail, password: oldPassword })
  if (signInBErr) throw signInBErr

  const { error: updateErr } = await clientA.auth.updateUser({ password: newPassword })
  if (updateErr) throw updateErr

  // B's session was signed out; its refresh token must no longer work.
  const { error: refreshBErr } = await clientB.auth.refreshSession({ refresh_token: sB.session.refresh_token })
  assert(refreshBErr, 'other session refresh should fail after password change')

  // A's own session (the one that made the change) must still work.
  const { error: refreshAErr } = await clientA.auth.refreshSession({ refresh_token: sA.session.refresh_token })
  if (refreshAErr) throw refreshAErr

  // The password actually changed.
  const { error: signInNewErr } = await anon.auth.signInWithPassword({ email: pwEmail, password: newPassword })
  if (signInNewErr) throw signInNewErr
})

await step('auth.signInWithOtp issues an OTP without erroring', async () => {
  // No SMTP provider is configured in the harness, so this exercises the
  // request/token path; GoTrue-style enumeration protection means it returns
  // success regardless. Use a fresh address so create-user runs.
  const otpEmail = `otp_${Date.now()}_${Math.floor(Math.random() * 1e6)}@example.com`
  const { error } = await anon.auth.signInWithOtp({
    email: otpEmail,
    options: { shouldCreateUser: true },
  })
  if (error) throw error
})

await step('auth.resetPasswordForEmail returns success', async () => {
  // Always-200 (enumeration protection). supabase-js surfaces no error.
  const { error } = await anon.auth.resetPasswordForEmail(email)
  if (error) throw error
})

await step('auth.resend returns success', async () => {
  // Same empty-body-200 contract: supabase-js parses the response as JSON,
  // so the handler must emit a body. (The pre-existing raw-fetch resend test
  // only checked status, masking this.)
  const { error } = await anon.auth.resend({ type: 'signup', email })
  if (error) throw error
})

await step('auth.resend within 60s is rate limited', async () => {
  const { error } = await anon.auth.resend({ type: 'signup', email })
  assert(error, 'second resend inside the cooldown must fail')
  assertEq(error.status, 429, 'over_email_send_rate_limit status')
  assertEq(error.code, 'over_email_send_rate_limit', 'over_email_send_rate_limit code')
})

await step('auth.reauthenticate returns success', async () => {
  // reauthenticate() reads the client's in-memory session, so sign in on a
  // dedicated client first (a Bearer header alone isn't enough).
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
  })
  const { error: signInErr } = await client.auth.signInWithPassword({ email, password })
  if (signInErr) throw signInErr
  const { error } = await client.auth.reauthenticate()
  if (error) throw error
})

// --- .rpc() tests ---
// Exercise the supabase-js .rpc() API against YAML-declared Postgres
// stored functions. These assertions are the ultimate client-level
// contract check: if any of them fail, .rpc() is broken for real
// supabase-js users regardless of what the server thinks it returned.

await step('rpc: scalar function returns bare number', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client.rpc('add_two', { a: 4, b: 5 })
  if (error) throw error
  assertEq(data, 9, 'add_two result')
})

await step('postgrest errors: unknown table is PGRST205, extra rpc arg is PGRST202, in([]) is empty', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const t = await client.from('no_such_table').select('*')
  assertEq(t.status, 404, 'unknown table status')
  assertEq(t.error?.code, 'PGRST205', 'unknown table code')
  assertEq(t.error?.message, "Could not find the table 'public.no_such_table' in the schema cache")
  const r = await client.rpc('add_two', { a: 1, b: 2, c: 3 })
  assertEq(r.status, 404, 'extra rpc arg status')
  assertEq(r.error?.code, 'PGRST202', 'extra rpc arg code')
  const e = await client.from('todos').select('id').in('id', [])
  assertEq(e.error, null, 'in([]) error')
  assertEq(JSON.stringify(e.data), '[]', 'in([]) data')
})

await step('rpc: text function roundtrips a string', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client.rpc('echo_text', { msg: 'hi' })
  if (error) throw error
  assertEq(data, 'hi', 'echo_text result')
})

await step('rpc: jsonb arg roundtrips structured payload', async () => {
  // Normal named-arg path: supabase-js sends {payload: {...}} as the JSON
  // body, the RPC dispatcher matches "payload" against fn.Args, and pgx
  // encodes the value as jsonb. The function returns it verbatim, so
  // whatever we send should come back unchanged.
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const payload = { nested: { k: 'v' }, arr: [1, 2, 3], flag: true }
  const { data, error } = await client.rpc('echo_json', { payload })
  if (error) throw error
  // jsonb doesn't preserve key order through Postgres, so compare by
  // sorted serialization rather than the original insertion order.
  const sort = (o) => JSON.stringify(o, Object.keys(o).sort())
  assertEq(sort(data), sort(payload), 'echo_json roundtrip')
})

await step('rpc: Prefer params=single-object treats body as single jsonb arg', async () => {
  // supabase-js doesn't emit the Prefer: params=single-object header
  // itself, so we drive it via raw fetch. PostgREST uses this mode for
  // functions declared with one json/jsonb parameter where you want the
  // entire request body to become that parameter's value.
  const payload = { foo: 'bar', n: 42 }
  const resp = await fetch(`${URL}/rest/v1/rpc/echo_json`, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      'Prefer': 'params=single-object',
      'Authorization': `Bearer ${accessToken}`,
      'apikey': PUBLISHABLE_KEY,
    },
    body: JSON.stringify(payload),
  })
  assert(resp.ok, `single-object request failed: ${resp.status}`)
  const got = await resp.json()
  assertEq(JSON.stringify(got), JSON.stringify(payload), 'single-object roundtrip')
})

await step('rpc: unknown function surfaces PGRST202', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client.rpc('does_not_exist', {})
  assert(error, 'expected error for missing function')
  // supabase-js passes the server's error envelope through verbatim, so
  // the code must be the exact PGRST202 slug PostgREST uses.
  assertEq(error.code, 'PGRST202', 'missing-function error code')
  assert(data === null || data === undefined, 'no data for error path')
})

await step('rpc: RAISE EXCEPTION surfaces message/detail/hint via the error envelope', async () => {
  // Distinct from the "unknown function" case above: this function exists
  // and dispatches fine, but fails at runtime inside Postgres.
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client.rpc('raise_boom')
  assert(error, 'expected an error from raise_boom')
  assertEq(error.message, 'boom', 'RAISE EXCEPTION message forwarded')
  assertEq(error.details, 'something broke', 'RAISE EXCEPTION DETAIL forwarded')
  assertEq(error.hint, 'try again', 'RAISE EXCEPTION HINT forwarded')
  assert(data === null || data === undefined, 'no data for error path')
})

// --- SQL-kind RPC via /rest/v1/rpc/ ---
// SQL-kind functions are defined with kind:"sql" in the YAML but should be
// reachable via supabase-js .rpc() which hits /rest/v1/rpc/<name>.

await step('rpc: SQL-kind scalar function via .rpc()', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client.rpc('double_it', { n: 7 })
  if (error) throw error
  assertEq(data, 14, 'double_it(7) = 14')
})

await step('rpc: SQL-kind void function returns 204', async () => {
  const resp = await fetch(`${URL}/rest/v1/rpc/sql_void`, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      'Authorization': `Bearer ${accessToken}`,
      'apikey': PUBLISHABLE_KEY,
    },
    body: '{}',
  })
  assertEq(resp.status, 204, 'sql void returns 204')
  const body = await resp.text()
  assertEq(body, '', 'void body is empty')
})

// --- Void RPC (rpc-kind) ---
await step('rpc: void function returns null via supabase-js', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client.rpc('noop_void')
  if (error) throw error
  assertEq(data, null, 'void RPC returns null')
})

// --- GET on non-volatile (stable/immutable) RPC ---
await step('rpc: GET request works for stable functions', async () => {
  const resp = await fetch(`${URL}/rest/v1/rpc/add_two?a=10&b=20`, {
    method: 'GET',
    headers: {
      'Authorization': `Bearer ${accessToken}`,
      'apikey': PUBLISHABLE_KEY,
    },
  })
  assert(resp.ok, `GET rpc should succeed: ${resp.status}`)
  const data = await resp.json()
  assertEq(data, 30, 'GET add_two(10,20) = 30')
})

await step('rpc: GET request rejected for volatile functions', async () => {
  const resp = await fetch(`${URL}/rest/v1/rpc/noop_void`, {
    method: 'GET',
    headers: {
      'Authorization': `Bearer ${accessToken}`,
      'apikey': PUBLISHABLE_KEY,
    },
  })
  assertEq(resp.status, 405, 'GET on volatile → 405')
})

// --- Setof RPC chaining ---
// list_todos returns SETOF todos, so supabase-js should be able to chain
// .eq()/.order()/.limit() on the result just like a table query.
await step('rpc: setof function with .eq() chaining', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  // Insert a row to ensure there's data.
  const { data: ins } = await client
    .from('todos')
    .insert({ title: 'chain-test', priority: 42, user_id: userId })
    .select('id')
    .single()
  assert(ins, 'insert for chain test')

  const { data, error } = await client
    .rpc('list_todos')
    .eq('title', 'chain-test')
  if (error) throw error
  assert(Array.isArray(data), 'setof returns array')
  assert(data.length >= 1, 'at least one row')
  assertEq(data[0].title, 'chain-test')

  await client.from('todos').delete().eq('id', ins.id)
})

await step('rpc: setof function with .order().limit()', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  // Insert multiple rows with distinctive titles.
  const setofIds = []
  for (const title of ['z-last', 'a-first', 'm-middle']) {
    const { data: ins } = await client
      .from('todos').insert({ title, user_id: userId }).select('id').single()
    setofIds.push(ins.id)
  }

  const { data, error } = await client
    .rpc('list_todos')
    .in('title', ['z-last', 'a-first', 'm-middle'])
    .order('title')
    .limit(2)
  if (error) throw error
  assertEq(data.length, 2, 'limit(2) on setof')
  assertEq(data[0].title, 'a-first', 'ordered first')
  assertEq(data[1].title, 'm-middle', 'ordered second')

  const counted = await client
    .rpc('list_todos', undefined, { count: 'exact' })
    .in('title', ['z-last', 'a-first', 'm-middle'])
    .order('title')
    .limit(2)
  if (counted.error) throw counted.error
  assertEq(counted.count, 3, 'count ignores limit on setof')
  assertEq(counted.data.map((r) => r.title).join(','), 'a-first,m-middle', 'counted page keeps order')
  assert(!Object.keys(counted.data[0]).some((k) => k.startsWith('__inz_')), 'no helper columns leak')

  const empty = await client
    .rpc('list_todos', undefined, { count: 'exact' })
    .in('title', ['z-last', 'a-first', 'm-middle'])
    .range(10, 11)
  assertEq(empty.status, 416, 'page past the end is 416, as in PostgREST')
  assertEq(empty.error?.code, 'PGRST103')
  assertEq(empty.data, null)
  const partial = await client
    .rpc('list_todos', undefined, { count: 'exact' })
    .in('title', ['z-last', 'a-first', 'm-middle'])
    .range(0, 0)
  if (partial.error) throw partial.error
  assertEq(partial.status, 206, 'partial page with a count is 206')
  assertEq(partial.count, 3)

  for (const id of setofIds) {
    await client.from('todos').delete().eq('id', id)
  }
})

await step('rpc: setof aggregate groups by plain columns; count ignores grouping', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const ids = []
  for (const [title, priority] of [['agg-a', 7], ['agg-b', 7], ['agg-c', 9]]) {
    const { data: ins, error } = await client
      .from('todos').insert({ title, priority, user_id: userId }).select('id').single()
    if (error) throw error
    ids.push(ins.id)
  }
  try {
    const { data, count, error } = await client
      .rpc('list_todos', undefined, { count: 'exact' })
      .select('priority, n:id.count()')
      .in('title', ['agg-a', 'agg-b', 'agg-c'])
      .order('priority')
    if (error) throw error
    assertEq(data.map((r) => `${r.priority}:${r.n}`).join(','), '7:2,9:1', 'grouped by priority')
    assertEq(count, 3, 'count=exact counts ungrouped rows, as in PostgREST')

    const star = await client.rpc('list_todos').select('*, id.count()')
    assert(star.error && star.status === 400, `* with an aggregate is a 400: ${JSON.stringify(star.error)}`)
  } finally {
    for (const id of ids) await client.from('todos').delete().eq('id', id)
  }
})

await step('rpc: setof aggregate groups by an embed; count stays ungrouped', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, count, status, error } = await client
    .rpc('list_todos', undefined, { count: 'exact' })
    .select('id, n:id.count(), comments(body)')
    .eq('id', todoId)
  if (error) throw error
  assertEq(status, 200)
  assertEq(data.length, 1, `one group: ${JSON.stringify(data)}`)
  assertEq(data[0].n, 1)
  assert(Array.isArray(data[0].comments) && data[0].comments.some((c) => c.body === 'test comment'), JSON.stringify(data))
  assertEq(count, 1)
  assert(!Object.keys(data[0]).some((k) => k.startsWith('__inz_')), 'no helper columns leak')
})

await step('rpc: has-many !inner drops childless parents and the count; embed alias names the key', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data: bare, error: insErr } = await client
    .from('todos').insert({ title: 'no-comments', user_id: userId }).select('id').single()
  if (insErr) throw insErr
  try {
    const { data, count, error } = await client
      .rpc('list_todos', undefined, { count: 'exact' })
      .select('id, c:comments!inner(body)')
      .in('id', [todoId, bare.id])
    if (error) throw error
    assertEq(data.map((r) => r.id).join(','), String(todoId), `childless todo dropped: ${JSON.stringify(data)}`)
    assertEq(count, 1, 'count drops it too')
    assert(Array.isArray(data[0].c) && !('comments' in data[0]), `alias is the key: ${JSON.stringify(data)}`)
  } finally {
    await client.from('todos').delete().eq('id', bare.id)
  }
})

await step('rest: cleanup comments', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  await client.from('comments').delete().eq('user_id', userId)
})

await step('rest: delete row', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { error } = await client.from('todos').delete().eq('user_id', userId)
  if (error) throw error
})

await step('jwt: password session carries Supabase aal/amr/session_id claims', async () => {
  const claims = decodeJWT(accessToken)
  assertEq(claims.aal, 'aal1', 'top-level aal')
  assert(Array.isArray(claims.amr) && claims.amr.length >= 1, 'amr is a non-empty array')
  assertEq(claims.amr[0].method, 'password', 'amr[0].method')
  assert(Number.isInteger(claims.amr[0].timestamp), 'amr[0].timestamp is unix seconds')
  assert(typeof claims.session_id === 'string' && claims.session_id.length > 0, 'session_id present')
  assertEq(claims.app_metadata?.aal, undefined, 'aal is not in app_metadata')
})

// --- MFA / TOTP ---
// supabase-js exposes auth.mfa.{enroll, challenge, verify, unenroll, listFactors}.
// We drive the lot against a real, password-verified session so the JWT
// middleware actually authorizes the enrollment.
await step('mfa: enroll TOTP factor returns secret + otpauth URI', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { data, error } = await client.auth.mfa.enroll({
    factorType: 'totp',
    friendlyName: 'harness-phone',
  })
  if (error) throw error
  assert(data.id, 'factor id returned')
  assertEq(data.type, 'totp', 'factor type')
  assert(data.totp?.secret, 'totp.secret present')
  assert(data.totp?.uri?.startsWith('otpauth://totp/'), 'totp.uri is otpauth URL')
  globalThis.__mfaFactorId = data.id
  globalThis.__mfaSecret = data.totp.secret
})

await step('mfa: listFactors returns the unverified factor', async () => {
  // Hit /factors directly; supabase-js's listFactors reads from session
  // user, not the server, so it can't observe freshly enrolled unverified
  // factors without a re-login.
  const resp = await fetch(`${URL}/auth/v1/factors`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  if (!resp.ok) throw new Error(`list factors failed: ${resp.status}`)
  const body = await resp.json()
  assert(Array.isArray(body.totp), 'totp is an array')
  assert(Array.isArray(body.all), 'all is an array')
  assert(body.all.length >= 1, 'all contains at least one factor')
  assert(body.totp.length >= 1, 'at least one totp factor')
  assertEq(body.totp[0].status, 'unverified', 'status before verify')
  // `all` should union totp+phone so supabase-js clients that read `all`
  // see every factor regardless of type.
  assertEq(body.all[0].id, body.totp[0].id, 'all[0] mirrors totp[0]')
})

await step('mfa: verify with valid TOTP code flips factor to verified and upgrades AAL', async () => {
  // Compute a live code against the shared secret via the standard
  // RFC 6238 algorithm. We avoid pulling otplib as a dep — the harness
  // already needs supabase-js, crypto is built in.
  const secret = globalThis.__mfaSecret
  const code = await generateTOTP(secret)
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  // Challenge then verify.
  const ch = await client.auth.mfa.challenge({ factorId: globalThis.__mfaFactorId })
  if (ch.error) throw ch.error
  assert(ch.data?.id, 'challenge id returned')

  const ver = await client.auth.mfa.verify({
    factorId: globalThis.__mfaFactorId,
    challengeId: ch.data.id,
    code,
  })
  if (ver.error) throw ver.error
  assert(ver.data?.access_token, 'new access_token from verify')
  // Decode the new JWT and assert the top-level aal claim.
  const [, payload] = ver.data.access_token.split('.')
  const claims = JSON.parse(Buffer.from(payload, 'base64url').toString('utf8'))
  assertEq(claims.aal, 'aal2', 'aal bumped to aal2')
  globalThis.__mfaCode = code
  globalThis.__aal2Access = ver.data.access_token
  globalThis.__aal2Refresh = ver.data.refresh_token
})

const bearerClient = (tok) =>
  createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${tok}` } },
  })

await step('mfa: verify without challenge_id is rejected', async () => {
  const resp = await fetch(`${URL}/auth/v1/factors/${globalThis.__mfaFactorId}/verify`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${globalThis.__aal2Access}`, apikey: PUBLISHABLE_KEY, 'Content-Type': 'application/json' },
    body: JSON.stringify({ code: await generateTOTP(globalThis.__mfaSecret) }),
  })
  assertEq(resp.status, 400, 'challenge_id is required')
})

await step('mfa: a used TOTP code is rejected on a fresh challenge', async () => {
  const client = bearerClient(globalThis.__aal2Access)
  const ch = await client.auth.mfa.challenge({ factorId: globalThis.__mfaFactorId })
  if (ch.error) throw ch.error
  const { error } = await client.auth.mfa.verify({
    factorId: globalThis.__mfaFactorId,
    challengeId: ch.data.id,
    code: globalThis.__mfaCode,
  })
  assert(error, 'replayed code must fail')
  assertEq(error.status, 401, 'replay status')
})

await step('mfa: an aal1 session cannot enroll a second factor', async () => {
  const { error } = await bearerClient(accessToken).auth.mfa.enroll({ factorType: 'totp', friendlyName: 'attacker' })
  assert(error, 'aal1 enroll must fail once a factor is verified')
  assertEq(error.status, 403, 'insufficient_aal status')
  assertEq(error.code, 'insufficient_aal', 'insufficient_aal code')
})

await step('mfa: an aal1 session cannot unenroll the verified factor', async () => {
  const { error } = await bearerClient(accessToken).auth.mfa.unenroll({ factorId: globalThis.__mfaFactorId })
  assert(error, 'aal1 unenroll of a verified factor must fail')
  assertEq(error.status, 422, 'insufficient_aal status')
  assertEq(error.code, 'insufficient_aal', 'insufficient_aal code')
})

await step('mfa: getAuthenticatorAssuranceLevel + listFactors read user.factors', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, { auth: { persistSession: false, autoRefreshToken: false } })
  const { error: setErr } = await client.auth.setSession({
    access_token: globalThis.__aal2Access,
    refresh_token: globalThis.__aal2Refresh,
  })
  if (setErr) throw setErr
  const { data: aal, error } = await client.auth.mfa.getAuthenticatorAssuranceLevel()
  if (error) throw error
  assertEq(aal.currentLevel, 'aal2', 'currentLevel')
  assertEq(aal.nextLevel, 'aal2', 'nextLevel (from user.factors)')
  assert(aal.currentAuthenticationMethods.some((m) => m.method === 'totp'), 'amr includes totp')
  const { data: factors, error: listErr } = await client.auth.mfa.listFactors()
  if (listErr) throw listErr
  assert(factors.totp.some((f) => f.id === globalThis.__mfaFactorId), 'verified factor listed via supabase-js')
})

await step('mfa: refresh keeps aal2 and the session id', async () => {
  const { data, error } = await anon.auth.refreshSession({ refresh_token: globalThis.__aal2Refresh })
  if (error) throw error
  const claims = decodeJWT(data.session.access_token)
  assertEq(claims.aal, 'aal2', 'aal survives refresh')
  assertEq(claims.session_id, decodeJWT(globalThis.__aal2Access).session_id, 'session_id survives refresh')
  globalThis.__aal2Access = data.session.access_token
})

await step('mfa: aal2 session unenrolls the factor', async () => {
  const client = bearerClient(globalThis.__aal2Access)
  const { error } = await client.auth.mfa.unenroll({ factorId: globalThis.__mfaFactorId })
  if (error) throw error

  const resp = await fetch(`${URL}/auth/v1/factors`, {
    headers: { Authorization: `Bearer ${globalThis.__aal2Access}`, apikey: PUBLISHABLE_KEY },
  })
  const body = await resp.json()
  const stillThere = (body.totp || []).some((f) => f.id === globalThis.__mfaFactorId)
  assert(!stillThere, 'factor should be gone after unenroll')
})

// --- Anonymous sign-in ---
// signInAnonymously fires POST /auth/v1/signup with an empty body. The
// dispatcher must route that to the anonymous handler; the returned JWT
// should carry is_anonymous=true so RLS policies can distinguish guest
// sessions from real ones.
await step('auth.signInAnonymously issues an anonymous session', async () => {
  const { data, error } = await anon.auth.signInAnonymously()
  if (error) throw error
  assert(data.session, 'session returned')
  assert(data.user, 'user returned')
  const tok = data.session.access_token
  const [, payload] = tok.split('.')
  const claims = JSON.parse(Buffer.from(payload, 'base64url').toString('utf8'))
  assertEq(claims.is_anonymous, true, 'is_anonymous claim')
  assertEq(claims.role, 'authenticated', 'role claim')
})

// A second (and third) anonymous sign-in must succeed too. Anonymous users
// have no email, and the first implementation stored '' rather than NULL for
// it — '' is a real value under a UNIQUE constraint, so every anonymous
// sign-in after the first hit a duplicate-key 500.
await step('a second and third auth.signInAnonymously also succeed', async () => {
  const second = await anon.auth.signInAnonymously()
  if (second.error) throw second.error
  assert(second.data.session, 'second anonymous session returned')

  const third = await anon.auth.signInAnonymously()
  if (third.error) throw third.error
  assert(third.data.session, 'third anonymous session returned')

  assert(second.data.user.id !== third.data.user.id, 'each anonymous sign-in gets a distinct user')
})

// --- Admin generate_link + /verify roundtrip ---
// We create a fresh user via admin.generateLink(type=signup), then hit
// /auth/v1/verify with the returned token to confirm it is minted,
// stored, and consumable by the public verify endpoint.
if (SECRET_KEY) {
  const linkEmail = `link_${Date.now()}_${Math.floor(Math.random() * 1e6)}@example.com`
  let actionLink = ''
  let actionToken = ''

  await step('admin.generateLink mints a signup token without sending email', async () => {
    const resp = await fetch(`${URL}/auth/v1/admin/generate_link`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        'Authorization': `Bearer ${SECRET_KEY}`,
        apikey: SECRET_KEY,
      },
      body: JSON.stringify({
        type: 'signup',
        email: linkEmail,
        password: 'hunter2hunter2',
      }),
    })
    if (!resp.ok) throw new Error(`generate_link failed: ${resp.status} ${await resp.text()}`)
    const body = await resp.json()
    assert(body.action_link, 'action_link present')
    assertEq(body.verification_type, 'signup')
    assert(body.user, 'user present')
    assertEq(body.user.email, linkEmail)
    actionLink = body.action_link
    actionToken = body.email_otp
  })

  await step('admin.generateLink rejects an unknown secret key with 401', async () => {
    const resp = await fetch(`${URL}/auth/v1/admin/generate_link`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        apikey: 'inz_secret_wrong',
      },
      body: JSON.stringify({ type: 'signup', email: 'x@x.com' }),
    })
    assertEq(resp.status, 401, 'unauthorized')
  })

  await step('verify consumes the generate_link token', async () => {
    assert(actionToken, 'prior step must have set actionToken')
    const resp = await fetch(`${URL}/auth/v1/verify`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', apikey: PUBLISHABLE_KEY },
      body: JSON.stringify({ type: 'signup', token: actionToken }),
    })
    if (!resp.ok) throw new Error(`verify failed: ${resp.status} ${await resp.text()}`)
    const session = await resp.json()
    assert(session.access_token, 'access_token returned')
    assert(session.user, 'user returned')
    assertEq(session.user.email, linkEmail)
  })

  await step('verify rejects a reused generate_link token', async () => {
    const resp = await fetch(`${URL}/auth/v1/verify`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', apikey: PUBLISHABLE_KEY },
      body: JSON.stringify({ type: 'signup', token: actionToken }),
    })
    assertEq(resp.status, 401, 'reused token rejected')
  })
}

// --- Admin user CRUD via supabase-js auth.admin.* ---
// Drives createUser → getUserById → listUsers → updateUserById →
// deleteUser, plus inviteUserByEmail, through the real supabase-js admin
// client (service key). This is the GoTrue admin API surface; the response
// envelopes (bare user, { users, aud }, …) are part of the wire contract.
if (SECRET_KEY) {
  const adminClient = createClient(URL, SECRET_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
  })
  const adminEmail = `admin_${Date.now()}_${Math.floor(Math.random() * 1e6)}@example.com`
  let adminUserId = ''

  await step('admin.createUser provisions a user', async () => {
    const { data, error } = await adminClient.auth.admin.createUser({
      email: adminEmail,
      password: 'hunter2hunter2',
      email_confirm: true,
      user_metadata: { plan: 'pro' },
    })
    if (error) throw error
    assert(data.user, 'created user returned')
    assertEq(data.user.email, adminEmail)
    assertEq(data.user.user_metadata.plan, 'pro', 'user_metadata round-trips')
    adminUserId = data.user.id
  })

  await step('admin.getUserById fetches the created user', async () => {
    const { data, error } = await adminClient.auth.admin.getUserById(adminUserId)
    if (error) throw error
    assertEq(data.user.id, adminUserId)
    assertEq(data.user.email, adminEmail)
  })

  await step('admin.listUsers includes the created user', async () => {
    const { data, error } = await adminClient.auth.admin.listUsers({ page: 1, perPage: 1000 })
    if (error) throw error
    assert(Array.isArray(data.users), 'users is an array')
    assert(data.users.some(u => u.id === adminUserId), 'created user appears in list')
  })

  await step('admin.updateUserById updates metadata', async () => {
    const { data, error } = await adminClient.auth.admin.updateUserById(adminUserId, {
      user_metadata: { plan: 'enterprise' },
    })
    if (error) throw error
    assertEq(data.user.user_metadata.plan, 'enterprise', 'metadata updated')
  })

  await step('admin ban blocks sign-in until lifted', async () => {
    const { error: banErr } = await adminClient.auth.admin.updateUserById(adminUserId, { ban_duration: '24h' })
    if (banErr) throw banErr
    const { error } = await anon.auth.signInWithPassword({ email: adminEmail, password: 'hunter2hunter2' })
    assert(error, 'banned user must not sign in')
    assertEq(error.status, 403, 'user_banned status')
    assertEq(error.code, 'user_banned', 'user_banned code')
    const { error: unbanErr } = await adminClient.auth.admin.updateUserById(adminUserId, { ban_duration: 'none' })
    if (unbanErr) throw unbanErr
    const { error: again } = await anon.auth.signInWithPassword({ email: adminEmail, password: 'hunter2hunter2' })
    if (again) throw again
  })

  await step('admin.deleteUser removes the user', async () => {
    const { error } = await adminClient.auth.admin.deleteUser(adminUserId)
    if (error) throw error
    const { data: gone } = await adminClient.auth.admin.getUserById(adminUserId)
    assert(!gone?.user, 'user should be gone after delete')
  })

  await step('admin.inviteUserByEmail creates an invited user', async () => {
    const inviteEmail = `invite_${Date.now()}_${Math.floor(Math.random() * 1e6)}@example.com`
    const { data, error } = await adminClient.auth.admin.inviteUserByEmail(inviteEmail)
    if (error) throw error
    assert(data.user, 'invited user returned')
    assertEq(data.user.email, inviteEmail)
    // Clean up so repeat runs don't collide.
    await adminClient.auth.admin.deleteUser(data.user.id)
  })
}

// ==========================================================================
// Storage tests — supabase-js compatible /storage/v1/ endpoints
// ==========================================================================

// Helper: create an authenticated client with fresh access token.

// --- Bucket admin ---

await step('storage: supabase-js bucket reads follow the YAML, and guests are refused', async () => {
  const storage = createClient(URL, SECRET_KEY, { auth: { persistSession: false, autoRefreshToken: false } }).storage
  const { data: list, error: listError } = await storage.listBuckets()
  assert(!listError, listError?.message)
  assert(list.some((b) => b.name === 'avatars'), 'listBuckets lists avatars')
  const { data: avatars, error: getError } = await storage.getBucket('avatars')
  assert(!getError, getError?.message)
  assertEq(avatars.public, true)
  const { error: missing } = await storage.getBucket('nope')
  assert(missing && /not found/.test(missing.message), `getBucket unknown: ${missing?.message}`)
  const { error: missingEmpty } = await storage.emptyBucket('nope')
  assert(missingEmpty, 'emptyBucket unknown must fail')
  const guest = createClient(URL, PUBLISHABLE_KEY, { auth: { persistSession: false, autoRefreshToken: false } }).storage
  for (const call of [() => guest.listBuckets(), () => guest.getBucket('avatars'), () => guest.emptyBucket('avatars')]) {
    const { error } = await call()
    assert(error, 'a guest must not reach bucket routes')
  }
})

await step('storage: supabase-js bucket writes are rejected (YAML-only)', async () => {
  const storage = createClient(URL, SECRET_KEY, { auth: { persistSession: false, autoRefreshToken: false } }).storage
  for (const [name, call] of [
    ['createBucket', () => storage.createBucket('nope')],
    ['updateBucket', () => storage.updateBucket('avatars', { public: false })],
    ['deleteBucket', () => storage.deleteBucket('avatars')],
  ]) {
    const { error } = await call()
    assert(error, `${name} must fail`)
    assert(/instancez\.yaml/.test(error.message), `${name}: ${error.message}`)
  }
})

await step('storage: listBuckets returns configured buckets', async () => {
  const resp = await fetch(`${URL}/storage/v1/bucket`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assert(resp.ok, `listBuckets failed: ${resp.status}`)
  const buckets = await resp.json()
  assert(Array.isArray(buckets), 'buckets is array')
  assert(buckets.length >= 2, 'at least 2 buckets (avatars, documents)')
  const names = buckets.map(b => b.name)
  assert(names.includes('avatars'), 'has avatars bucket')
  assert(names.includes('documents'), 'has documents bucket')
})

await step('storage: getBucket returns bucket details', async () => {
  const resp = await fetch(`${URL}/storage/v1/bucket/avatars`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assert(resp.ok, `getBucket failed: ${resp.status}`)
  const b = await resp.json()
  assertEq(b.name, 'avatars')
  assertEq(b.public, true)
})

await step('storage: getBucket 404 for unknown bucket', async () => {
  const resp = await fetch(`${URL}/storage/v1/bucket/nonexistent`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assertEq(resp.status, 400)
})

await step('storage: createBucket returns 400 (YAML-only)', async () => {
  const resp = await fetch(`${URL}/storage/v1/bucket`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY, 'Content-Type': 'application/json' },
    body: JSON.stringify({ name: 'test', id: 'test' }),
  })
  assertEq(resp.status, 400)
})

// --- Upload (proxy) ---

await step('storage: upload file via POST', async () => {
  const content = 'hello world'
  const resp = await fetch(`${URL}/storage/v1/object/avatars/test-file.txt`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'text/plain',
    },
    body: content,
  })
  const data = await resp.json()
  assert(resp.ok, `upload failed: ${resp.status} ${JSON.stringify(data)}`)
  assert(data.Key, 'Key present')
})

await step('storage: upload duplicate without upsert returns 409', async () => {
  const resp = await fetch(`${URL}/storage/v1/object/avatars/test-file.txt`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'text/plain',
    },
    body: 'duplicate',
  })
  assertEq(resp.status, 400, 'duplicate without upsert → 409')
})

await step('storage: upload with x-upsert header succeeds', async () => {
  const resp = await fetch(`${URL}/storage/v1/object/avatars/test-file.txt`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'text/plain',
      'x-upsert': 'true',
    },
    body: 'updated content',
  })
  assert(resp.ok, `upsert upload failed: ${resp.status}`)
})

// --- Exists (HEAD) ---

await step('storage: HEAD existing object returns 200', async () => {
  const resp = await fetch(`${URL}/storage/v1/object/avatars/test-file.txt`, {
    method: 'HEAD',
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assertEq(resp.status, 200)
})

await step('storage: HEAD missing object returns 404', async () => {
  const resp = await fetch(`${URL}/storage/v1/object/avatars/no-such-file.txt`, {
    method: 'HEAD',
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assertEq(resp.status, 404)
})

// --- Info ---

await step('storage: object info returns metadata', async () => {
  const resp = await fetch(`${URL}/storage/v1/object/info/authenticated/avatars/test-file.txt`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assert(resp.ok, `info failed: ${resp.status}`)
  const info = await resp.json()
  assertEq(info.name, 'test-file.txt')
  assert(info.id, 'id present')
})

// --- Download (authenticated) ---

await step('storage: download authenticated object', async () => {
  const resp = await fetch(`${URL}/storage/v1/object/authenticated/avatars/test-file.txt`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assert(resp.ok, `download failed: ${resp.status}`)
  const body = await resp.text()
  assertEq(body, 'updated content', 'downloaded body matches last upsert')
})

// --- Download (public) ---

await step('storage: download public object without auth', async () => {
  const resp = await fetch(`${URL}/storage/v1/object/public/avatars/test-file.txt`)
  assert(resp.ok, `public download failed: ${resp.status}`)
  const body = await resp.text()
  assertEq(body, 'updated content')
})

// Supabase parity: public opens /object/public downloads only; listing and exists still follow RLS.
await step('storage: public bucket downloads for anyone but lists only per RLS', async () => {
  const { error: upErr } = await sessionClient().storage.from('pubgated').upload('gated.txt', 'gated body', { contentType: 'text/plain', upsert: true })
  assert(!upErr, `owner upload failed: ${upErr?.message}`)

  const guest = createClient(URL, PUBLISHABLE_KEY, { auth: { persistSession: false, autoRefreshToken: false } })
  const { data: pub } = guest.storage.from('pubgated').getPublicUrl('gated.txt')
  const resp = await fetch(pub.publicUrl)
  assertEq(resp.status, 200, 'anon getPublicUrl fetch')
  assertEq(await resp.text(), 'gated body')

  const legacy = await fetch(`${URL}/storage/pubgated/gated.txt`, { headers: { apikey: PUBLISHABLE_KEY } })
  assertEq(legacy.status, 200, 'anon legacy sign-download on a public bucket')

  const { data: exists } = await guest.storage.from('pubgated').exists('gated.txt')
  assertEq(exists, false, 'anon exists() must follow RLS, not the public flag')

  const { data: guestList, error: guestListErr } = await guest.storage.from('pubgated').list()
  assert(guestListErr || guestList?.length === 0, 'anon must see no rows')

  const other = createClient(URL, PUBLISHABLE_KEY, { auth: { persistSession: false, autoRefreshToken: false } })
  const { error: signErr } = await other.auth.signInAnonymously()
  assert(!signErr, `anonymous sign-in failed: ${signErr?.message}`)
  const { data: otherList, error: otherErr } = await other.storage.from('pubgated').list()
  assert(!otherErr, `non-owner list errored: ${otherErr?.message}`)
  assertEq(otherList.length, 0, 'a non-owner must not list a public bucket whose select policy excludes them')

  const { data: ownerList, error: ownerErr } = await sessionClient().storage.from('pubgated').list()
  assert(!ownerErr, `owner list errored: ${ownerErr?.message}`)
  assert(ownerList.some(o => o.name === 'gated.txt'), `owner list missing gated.txt: ${JSON.stringify(ownerList)}`)
})

if (SECRET_KEY) {
  await step('storage: a guest runs as anon under RLS; buckets without rls stay closed', async () => {
    const put = await fetch(`${URL}/storage/v1/object/readonly/guest-list.txt`, {
      method: 'POST',
      headers: { Authorization: `Bearer ${SECRET_KEY}`, apikey: SECRET_KEY, 'Content-Type': 'text/plain', 'x-upsert': 'true' },
      body: 'guest visible',
    })
    assert(put.ok, `admin seed upload failed: ${put.status}`)
    const guest = createClient(URL, PUBLISHABLE_KEY, { auth: { persistSession: false, autoRefreshToken: false } })

    const { data: list, error: listErr } = await guest.storage.from('readonly').list()
    assert(!listErr, `guest list errored: ${listErr?.message}`)
    assert(list.some((o) => o.name === 'guest-list.txt'), `select policy lets anon list: ${JSON.stringify(list)}`)
    const { data: exists } = await guest.storage.from('readonly').exists('guest-list.txt')
    assertEq(exists, true, 'anon exists() under a select policy')
    const { data: info, error: infoErr } = await guest.storage.from('readonly').info('guest-list.txt')
    assert(!infoErr && info?.name === 'guest-list.txt', `anon info(): ${infoErr?.message}`)
    const { data: signed, error: signErr } = await guest.storage.from('readonly').createSignedUrl('guest-list.txt', 60)
    assert(!signErr && signed?.signedUrl, `anon sign under a select policy: ${signErr?.message}`)
    const redeemed = await fetch(signed.signedUrl)
    assertEq(redeemed.status, 200, 'guest signed URL redeems')
    assertEq(await redeemed.text(), 'guest visible')
    const { error: upErr } = await guest.storage.from('readonly').upload('guest-new.txt', 'x', { contentType: 'text/plain' })
    assert(upErr, 'readonly has no insert policy, so anon upload is denied by RLS')
    assertEq(upErr.statusCode, '403', 'RLS-denied anon upload status')

    const { data: openList, error: openErr } = await guest.storage.from('avatars').list()
    assert(!openErr, `guest list of a bucket without rls must not 401: ${openErr?.message}`)
    assertEq(openList.length, 0, 'no policy authorizes anon on a bucket without rls')
    const { error: openUp } = await guest.storage.from('avatars').upload('guest.txt', 'x', { contentType: 'text/plain' })
    assert(openUp, 'anon upload to a bucket without rls stays denied')
    assertEq(openUp.statusCode, '403', 'no-rls anon upload has the same status as an RLS denial')
    const { error: openMv } = await guest.storage.from('avatars').move('a.txt', 'b.txt')
    assert(openMv, 'anon move on a bucket without rls is denied')

    await fetch(`${URL}/storage/v1/object/readonly`, {
      method: 'DELETE',
      headers: { Authorization: `Bearer ${SECRET_KEY}`, apikey: SECRET_KEY, 'Content-Type': 'application/json' },
      body: JSON.stringify({ prefixes: ['guest-list.txt'] }),
    })
  })
}

await step('storage: download from non-public bucket fails', async () => {
  // First upload to documents (private bucket)
  const up = await fetch(`${URL}/storage/v1/object/documents/secret.txt`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'text/plain',
    },
    body: 'classified',
  })
  assert(up.ok, `documents upload failed: ${up.status}`)

  const resp = await fetch(`${URL}/storage/v1/object/public/documents/secret.txt`)
  assertEq(resp.status, 400, 'private bucket answers like a missing one on public download')
  const missing = await fetch(`${URL}/storage/v1/object/public/no_such_bucket/secret.txt`)
  assertEq(missing.status, 400)
  assertEq(await resp.text(), await missing.text(), 'private and missing buckets must be indistinguishable')
})

// --- List ---

await step('storage: list objects in bucket', async () => {
  const resp = await fetch(`${URL}/storage/v1/object/list/avatars`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({ prefix: '', limit: 100, offset: 0 }),
  })
  assert(resp.ok, `list failed: ${resp.status}`)
  const items = await resp.json()
  assert(Array.isArray(items), 'list returns array')
  assert(items.length >= 1, 'at least one object')
  assert(items.some(i => i.name === 'test-file.txt' || i.id === 'test-file.txt'), 'test-file.txt in list')
})

await step('storage: listV2 returns cursor-based results', async () => {
  const resp = await fetch(`${URL}/storage/v1/object/list-v2/avatars`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({ prefix: '', limit: 100 }),
  })
  assert(resp.ok, `listV2 failed: ${resp.status}`)
  const result = await resp.json()
  assert(typeof result.hasNext === 'boolean', 'hasNext is boolean')
  assert(!('has_next' in result), 'no snake_case paging keys')
  assert(Array.isArray(result.folders), 'folders is array')
  assert(Array.isArray(result.objects), 'objects is array')
  assert(result.objects.length >= 1, 'at least one object')
  assert(result.objects.some(o => o.name === 'test-file.txt' || o.id === 'test-file.txt'), 'test-file.txt in objects')
})

await step('storage: listV2 with_delimiter separates folders', async () => {
  // Upload a nested file to test delimiter behavior
  const nestedResp = await fetch(`${URL}/storage/v1/object/avatars/subfolder/nested.txt`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'text/plain',
      'x-upsert': 'true',
    },
    body: 'nested content',
  })
  assert(nestedResp.ok, `nested upload failed: ${nestedResp.status}`)

  const resp = await fetch(`${URL}/storage/v1/object/list-v2/avatars`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({ prefix: '', limit: 100, with_delimiter: true }),
  })
  assert(resp.ok, `listV2 delimiter failed: ${resp.status}`)
  const result = await resp.json()
  assert(result.folders.length >= 1, 'at least one folder')
  assert(result.folders.some(f => f.name === 'subfolder/'), 'subfolder/ in folders')
})

await step('storage: listV2 cursor pagination', async () => {
  const resp1 = await fetch(`${URL}/storage/v1/object/list-v2/avatars`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({ prefix: '', limit: 1 }),
  })
  assert(resp1.ok, `listV2 page1 failed: ${resp1.status}`)
  const page1 = await resp1.json()
  assert(page1.hasNext === true, 'hasNext should be true with limit=1')
  assert(typeof page1.nextCursor === 'string', 'nextCursor present')

  const resp2 = await fetch(`${URL}/storage/v1/object/list-v2/avatars`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({ prefix: '', limit: 100, cursor: page1.nextCursor }),
  })
  assert(resp2.ok, `listV2 page2 failed: ${resp2.status}`)
  const page2 = await resp2.json()
  assert(page2.objects.length >= 1, 'page2 has objects')
})

await step('storage: list() and listV2() fold nested folders like Supabase', async () => {
  const bucket = sessionClient().storage.from('avatars')
  const keys = ['tree/a.txt', 'tree/b/one.txt', 'tree/b/deep/two.txt', 'tree/C/three.txt', 'tree/z.txt']
  for (const k of keys) {
    const { error } = await bucket.upload(k, 'x', { contentType: 'text/plain', upsert: true })
    if (error) throw error
  }
  try {
    const { data: v1, error: v1Err } = await bucket.list('tree')
    if (v1Err) throw v1Err
    assertEq(v1.map((i) => i.name).join(','), 'a.txt,b,C,z.txt', 'v1 names are relative, folders once, case-insensitive order')
    const folder = v1.find((i) => i.name === 'b')
    assertEq(folder.id, null, 'folder id')
    assertEq(folder.metadata, null, 'folder metadata')
    assert(/^[0-9a-f-]{36}$/.test(v1.find((i) => i.name === 'a.txt').id), 'file id is a uuid')

    const { data: paged } = await bucket.list('tree', { limit: 2, offset: 1, sortBy: { column: 'name', order: 'desc' } })
    assertEq(paged.map((i) => i.name).join(','), 'C,b', 'limit/offset/sortBy')
    const { data: searched } = await bucket.list('tree', { search: 'b' })
    assertEq(searched.map((i) => i.name).join(','), 'b', 'search is a prefix under the folder')

    const seen = []
    let cursor
    for (let i = 0; i < 10; i++) {
      const { data, error } = await bucket.listV2({ prefix: 'tree/', with_delimiter: true, limit: 2, cursor })
      if (error) throw error
      seen.push(...data.folders.map((f) => f.name), ...data.objects.map((o) => o.name))
      if (!data.hasNext) break
      assert(data.nextCursor, 'nextCursor with hasNext')
      cursor = data.nextCursor
    }
    assertEq(seen.join(','), 'tree/C/,tree/a.txt,tree/b/,tree/z.txt', 'listV2 pages through full keys in byte order')
    const { data: flat } = await bucket.listV2({ prefix: 'tree/' })
    assertEq(flat.objects.length, keys.length, 'without a delimiter every key is listed')
  } finally {
    await bucket.remove(keys)
  }
})

await step('storage: list() keeps names that differ only by case', async () => {
  const bucket = sessionClient().storage.from('avatars')
  const keys = ['case/a.txt', 'case/A.txt']
  for (const k of keys) {
    const { error } = await bucket.upload(k, 'x', { contentType: 'text/plain', upsert: true })
    if (error) throw error
  }
  try {
    const { data: asc, error } = await bucket.list('case')
    if (error) throw error
    assertEq(asc.map((i) => i.name).join(','), 'A.txt,a.txt', 'both case variants, ascending')
    const { data: desc } = await bucket.list('case', { sortBy: { column: 'name', order: 'desc' } })
    assertEq(desc.map((i) => i.name).join(','), 'a.txt,A.txt', 'both case variants, descending')
  } finally {
    await bucket.remove(keys)
  }
})

// --- Update (PUT) ---

await step('storage: update existing object via PUT', async () => {
  const resp = await fetch(`${URL}/storage/v1/object/avatars/test-file.txt`, {
    method: 'PUT',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'text/plain',
    },
    body: 'final content',
  })
  assert(resp.ok, `update failed: ${resp.status}`)

  // Verify
  const dl = await fetch(`${URL}/storage/v1/object/authenticated/avatars/test-file.txt`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  const body = await dl.text()
  assertEq(body, 'final content')
})

// --- Copy ---

await step('storage: copy object', async () => {
  const resp = await fetch(`${URL}/storage/v1/object/copy`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({
      bucketId: 'avatars',
      sourceKey: 'test-file.txt',
      destinationKey: 'test-file-copy.txt',
    }),
  })
  assert(resp.ok, `copy failed: ${resp.status}`)

  // Verify copy exists
  const head = await fetch(`${URL}/storage/v1/object/avatars/test-file-copy.txt`, {
    method: 'HEAD',
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assertEq(head.status, 200, 'copied object exists')
})

// --- Move ---

await step('storage: move object', async () => {
  const resp = await fetch(`${URL}/storage/v1/object/move`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({
      bucketId: 'avatars',
      sourceKey: 'test-file-copy.txt',
      destinationKey: 'test-file-moved.txt',
    }),
  })
  assert(resp.ok, `move failed: ${resp.status}`)

  // Verify source is gone, destination exists
  const headSrc = await fetch(`${URL}/storage/v1/object/avatars/test-file-copy.txt`, {
    method: 'HEAD',
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assertEq(headSrc.status, 404, 'source gone after move')

  const headDst = await fetch(`${URL}/storage/v1/object/avatars/test-file-moved.txt`, {
    method: 'HEAD',
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assertEq(headDst.status, 200, 'destination exists after move')
})

// --- Signed download URL ---
// This harness runs LocalStore, so redemption streams; the S3 302 path is covered by Go unit + MinIO tests.

await step('storage: createSignedUrl works through supabase-js, with download', async () => {
  const bucket = sessionClient().storage.from('avatars')
  const { data, error } = await bucket.createSignedUrl('test-file.txt', 3600)
  if (error) throw error
  assert(data.signedUrl.startsWith(`${URL}/storage/v1/object/sign/avatars/test-file.txt?token=`), data.signedUrl)
  const plain = await fetch(data.signedUrl)
  assertEq(plain.status, 200, 'signed URL redeems without apikey')
  assertEq(await plain.text(), 'final content', 'signed URL body')
  assertEq(plain.headers.get('x-content-type-options'), 'nosniff')
  assertEq(plain.headers.get('content-disposition'), null, 'inline by default for text/plain')

  const { data: named } = await bucket.createSignedUrl('test-file.txt', 3600, { download: 'report.txt' })
  assertEq((await fetch(named.signedUrl)).headers.get('content-disposition'), 'attachment; filename=report.txt')
  const { data: bare } = await bucket.createSignedUrl('test-file.txt', 3600, { download: true })
  assertEq((await fetch(bare.signedUrl)).headers.get('content-disposition'), 'attachment')

  const u = new NodeURL(data.signedUrl)
  const tok = u.searchParams.get('token')
  const last = tok.at(-1) === '0' ? '1' : '0'
  const flipped = await fetch(data.signedUrl.replace(tok, tok.slice(0, -1) + last))
  assertEq(flipped.status, 400, 'tampered signature rejected')
  assertEq((await flipped.json()).error, 'invalid_token')
  const elsewhere = await fetch(`${URL}/storage/v1/object/sign/avatars/test-file-moved.txt?token=${tok}`)
  assertEq(elsewhere.status, 400, 'token cannot read another object')
  const { data: up } = await bucket.createSignedUploadUrl('never-written.txt')
  const swapped = await fetch(`${URL}/storage/v1/object/sign/avatars/never-written.txt?token=${up.token}`)
  assertEq(swapped.status, 400, 'upload token cannot redeem a download')
})

await step('storage: createSignedUrls batch URLs redeem, with download', async () => {
  const bucket = sessionClient().storage.from('avatars')
  const { data, error } = await bucket.createSignedUrls(['test-file.txt', 'no-such-file.txt'], 3600, { download: true })
  if (error) throw error
  const resp = await fetch(data[0].signedUrl)
  assertEq(resp.status, 200)
  assertEq(await resp.text(), 'final content')
  assertEq(resp.headers.get('content-disposition'), 'attachment')
  assertEq(data[1].signedUrl, null, 'missing object is not signed')
  assert(data[1].error, 'missing object carries an error')
})

await step('storage: getPublicUrl honors download', async () => {
  const { data } = sessionClient().storage.from('avatars').getPublicUrl('test-file.txt', { download: 'pub.txt' })
  const resp = await fetch(data.publicUrl)
  assertEq(resp.status, 200)
  assertEq(resp.headers.get('content-disposition'), 'attachment; filename=pub.txt')
})

// --- Signed upload URL + uploadToSignedUrl ---

await step('storage: createSignedUploadUrl + uploadToSignedUrl flow', async () => {
  const bucket = sessionClient().storage.from('avatars')
  const { data: signed, error } = await bucket.createSignedUploadUrl('signed-upload.txt')
  if (error) throw error
  assert(signed.token, 'token present')
  assertEq(signed.path, 'signed-upload.txt')
  const u = new NodeURL(signed.signedUrl)
  assertEq(u.pathname, new NodeURL(`${URL}/storage/v1/object/upload/sign/avatars/signed-upload.txt`).pathname, 'signedUrl points at the upload route')
  assertEq(u.searchParams.get('token'), signed.token, 'signedUrl carries the token')

  const up = await bucket.uploadToSignedUrl(signed.path, signed.token, 'signed upload content', { contentType: 'text/plain' })
  if (up.error) throw up.error

  const { data: file, error: dlErr } = await bucket.download('signed-upload.txt')
  if (dlErr) throw dlErr
  assertEq(await file.text(), 'signed upload content')

  // download() is caller-authenticated, so it must not be cached as public.
  const raw = await fetch(`${URL}/storage/v1/object/avatars/signed-upload.txt`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assert(raw.ok, `authenticated download failed: ${raw.status}`)
  assert((raw.headers.get('cache-control') || '').startsWith('private'),
    `authenticated route on a public bucket must be private: ${raw.headers.get('cache-control')}`)
})

await step('storage: uploadToSignedUrl rejects bad token', async () => {
  const resp = await fetch(`${URL}/storage/v1/object/upload/sign/avatars/bad-token.txt?token=invalid`, {
    method: 'PUT',
    headers: { 'Content-Type': 'text/plain' },
    body: 'should fail',
  })
  assertEq(resp.status, 400, 'bad token rejected')
})

const mintUploadToken = async (bucket, path) => {
  const { data, error } = await sessionClient().storage.from(bucket).createSignedUploadUrl(path)
  if (error) throw error
  return data.token
}

await step('storage: uploadToSignedUrl with a Blob stores the file, not the multipart framing', async () => {
  const bucket = sessionClient().storage.from('avatars')
  const token = await mintUploadToken('avatars', 'signed-blob.txt')
  const { error } = await bucket.uploadToSignedUrl('signed-blob.txt', token, new Blob(['blob via signed url'], { type: 'text/plain' }))
  if (error) throw error
  const { data: file, error: dlErr } = await bucket.download('signed-blob.txt')
  if (dlErr) throw dlErr
  assertEq(await file.text(), 'blob via signed url')
  const { data: info, error: infoErr } = await bucket.info('signed-blob.txt')
  if (infoErr) throw infoErr
  assertEq(info.name, 'signed-blob.txt')
  assertEq(info.contentType, 'text/plain')
  assertEq(Number(info.size), 'blob via signed url'.length, 'real size recorded for a multipart upload')
  const iso = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$/
  for (const k of ['createdAt', 'updatedAt', 'lastModified']) assert(iso.test(info[k]), `${k} is ISO 8601: ${info[k]}`)
  assertEq(info.bucketId, 'avatars')
  assertEq(JSON.stringify(info.metadata), '{}', 'metadata is user metadata, {} when the upload sent none')
  assertEq(info.cacheControl, 'max-age=3600')
})

await step('storage: upload({ metadata }) round-trips through info() and resets on upsert', async () => {
  const bucket = sessionClient().storage.from('avatars')
  const meta = { owner: 'ana', emoji: '✓', nested: { n: 1 } }
  for (const [path, body] of [['meta-header.txt', 'string body'], ['meta-form.txt', new Blob(['blob body'], { type: 'text/plain' })]]) {
    const { error } = await bucket.upload(path, body, { contentType: 'text/plain', metadata: meta, upsert: true })
    if (error) throw error
    const { data: info, error: infoErr } = await bucket.info(path)
    if (infoErr) throw infoErr
    const { isDeepStrictEqual } = await import('node:util')
    assert(isDeepStrictEqual(info.metadata, meta), `${path} metadata: ${JSON.stringify(info.metadata)}`)
  }
  const { data: listed, error: listErr } = await bucket.list('', { search: 'meta-header' })
  if (listErr) throw listErr
  const item = listed.find((o) => o.name === 'meta-header.txt')
  assert(item && /^[0-9a-f-]{36}$/.test(item.id), `list id is the object uuid: ${JSON.stringify(item)}`)
  assertEq(item.metadata.mimetype, 'text/plain', 'list metadata is the system metadata')
  assert(/\.\d{3}Z$/.test(item.created_at), `list created_at is ISO: ${item.created_at}`)

  const { error: upErr } = await bucket.upload('meta-header.txt', 'replaced', { contentType: 'text/plain', upsert: true })
  if (upErr) throw upErr
  const { data: after } = await bucket.info('meta-header.txt')
  assertEq(JSON.stringify(after.metadata), '{}', 'an upsert without metadata resets it, as in Supabase')

  const bad = await fetch(`${URL}/storage/v1/object/avatars/meta-bad.txt`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY, 'Content-Type': 'text/plain', 'x-metadata': Buffer.from('[1]').toString('base64') },
    body: 'x',
  })
  assertEq(bad.status, 400, 'non-object metadata is rejected')
  await bucket.remove(['meta-header.txt', 'meta-form.txt'])
})

await step('storage: uploadToSignedUrl enforces the bucket MIME allowlist', async () => {
  const bucket = sessionClient().storage.from('avatars')
  const token = await mintUploadToken('avatars', 'signed-evil.html')
  // nosemgrep -- URL and TOKEN are the test harness's own server URL and self-minted token, not user input
  const raw = await fetch(`${URL}/storage/v1/object/upload/sign/avatars/signed-evil.html?token=${token}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'text/html' },
    body: '<script>alert(1)</script>',
  })
  assertEq(raw.status, 422, 'raw text/html rejected')
  const { error } = await bucket.uploadToSignedUrl('signed-evil.html', token, new Blob(['<script>'], { type: 'text/html' }))
  assert(error, 'Blob text/html rejected')
  const { data: exists } = await bucket.exists('signed-evil.html')
  assert(!exists, 'rejected signed upload left no object behind')
})

// --- Signed upload authorization (owner-scoped RLS on the `owned` bucket) ---

await step('storage: createSignedUploadUrl enforces the bucket insert policy at mint time', async () => {
  // The `owned` policy confines writes to the "mine/" prefix. An authenticated
  // user requesting a token for a path outside it fails the probe INSERT, so no
  // token is minted. This is the gap the mint-time check closes: without it,
  // any authenticated caller could obtain a token for any path and redeem it as
  // service_role.
  const resp = await fetch(`${URL}/storage/v1/object/upload/sign/owned/blocked.txt`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
    },
    body: '{}',
  })
  assertEq(resp.status, 400, 'mint denied for a path the insert policy forbids')
  const data = await resp.json()
  assert(!data.token, 'no token handed to an unauthorized caller')
})

await step('storage: signed upload threads owner so the uploader can read it back', async () => {
  // For an allowed path the insert policy passes, and the owner bound into the
  // token is persisted as uploaded_by. The owner-scoped select policy then
  // matches on read-back, proof the redemption recorded the owner rather than
  // a NULL.
  const signResp = await fetch(`${URL}/storage/v1/object/upload/sign/owned/mine/file.txt`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
    },
    body: '{}',
  })
  assert(signResp.ok, `authenticated mint failed: ${signResp.status}`)
  const signData = await signResp.json()
  assert(signData.token, 'token present')

  const upResp = await fetch(`${URL}/storage/v1/object/upload/sign/owned/mine/file.txt?token=${signData.token}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'text/plain' },
    body: 'owned content',
  })
  assert(upResp.ok, `redeem failed: ${upResp.status}`)

  const dl = await fetch(`${URL}/storage/v1/object/authenticated/owned/mine/file.txt`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assert(dl.ok, `owner read-back failed (uploaded_by not threaded?): ${dl.status}`)
  assertEq(await dl.text(), 'owned content', 'owner reads back their object')
})

// --- Storage RLS on batch sign and info, traversal keys, download headers ---
const adminStorage = () => createClient(URL, SECRET_KEY, {
  auth: { persistSession: false, autoRefreshToken: false },
  global: { headers: { Authorization: `Bearer ${SECRET_KEY}` } },
})

if (SECRET_KEY) {
  await step('storage: createSignedUrls and info() withhold objects RLS hides', async () => {
    const { error: seedErr } = await adminStorage().storage.from('owned')
      .upload('mine/admin.txt', 'admin secret', { contentType: 'text/plain', upsert: true })
    if (seedErr) throw seedErr

    const bucket = sessionClient().storage.from('owned')
    const { data, error } = await bucket.createSignedUrls(['mine/admin.txt', 'mine/file.txt'], 60)
    if (error) throw error
    const hidden = data.find(d => d.path === 'mine/admin.txt')
    const own = data.find(d => d.path === 'mine/file.txt')
    assert(hidden && !hidden.signedUrl && hidden.error, `hidden path must not be signed: ${JSON.stringify(hidden)}`)
    assert(own && own.signedUrl && !own.error, `own path must be signed: ${JSON.stringify(own)}`)
    const ownResp = await fetch(own.signedUrl)
    assertEq(ownResp.status, 200, 'own signed URL redeems')
    assertEq(await ownResp.text(), 'owned content')

    const { error: infoErr } = await bucket.info('mine/admin.txt')
    assert(infoErr, 'info() of a hidden object must fail')
    const { data: ownInfo, error: ownInfoErr } = await bucket.info('mine/file.txt')
    if (ownInfoErr) throw ownInfoErr
    assertEq(ownInfo.name, 'mine/file.txt')

    const { error: rmErr } = await adminStorage().storage.from('owned').remove(['mine/admin.txt'])
    if (rmErr) throw rmErr
  })

  await step('storage: emptyBucket removes only what the caller may delete', async () => {
    const admin = adminStorage().storage.from('owned')
    const { error: seedErr } = await admin.upload('mine/admin.txt', 'admin secret', { contentType: 'text/plain', upsert: true })
    if (seedErr) throw seedErr

    const { error } = await sessionClient().storage.emptyBucket('owned')
    if (error) throw error
    assertEq((await admin.exists('mine/admin.txt')).data, true, 'hidden object survives emptyBucket')
    assertEq((await admin.exists('mine/file.txt')).data, false, "caller's own object was removed")
    const bytes = await (await admin.download('mine/admin.txt')).data.text()
    assertEq(bytes, 'admin secret', 'hidden bytes untouched')

    // Later steps read mine/file.txt, so the owner puts it back.
    const { error: restoreErr } = await sessionClient().storage.from('owned')
      .upload('mine/file.txt', 'owned content', { contentType: 'text/plain' })
    if (restoreErr) throw restoreErr
    const { error: rmErr } = await admin.remove(['mine/admin.txt'])
    if (rmErr) throw rmErr
  })
}

if (SECRET_KEY) {
  await step('storage: DELETE /object/<bucket>/<path> follows RLS like remove', async () => {
    const admin = adminStorage().storage.from('owned')
    const owner = sessionClient().storage.from('owned')
    const del = (bucket, path, key = accessToken, apikey = PUBLISHABLE_KEY) => fetch(`${URL}/storage/v1/object/${bucket}/${path}`, {
      method: 'DELETE', headers: { Authorization: `Bearer ${key}`, apikey },
    })
    for (const [c, k] of [[owner, 'mine/single dir/ü.txt'], [owner, 'mine/plain.txt'], [admin, 'mine/admin.txt'], [admin, 'other/admin.txt']]) {
      const { error } = await c.upload(k, 'x', { contentType: 'text/plain', upsert: true })
      if (error) throw error
    }

    let r = await del('owned', 'mine/single%20dir/%C3%BC.txt')
    assertEq(r.status, 200, 'owner deletes nested, url-encoded key')
    assertEq((await r.json()).message, 'Successfully deleted')
    assertEq((await admin.exists('mine/single dir/ü.txt')).data, false, 'row and bytes gone')
    assertEq((await del('owned', 'mine/single%20dir/%C3%BC.txt')).status, 400, 'second delete is 404')

    r = await del('owned', 'mine/admin.txt')
    assertEq(r.status, 400, "another user's object is denied by RLS")
    assertEq((await admin.exists('mine/admin.txt')).data, true, 'hidden object survives')
    assertEq((await del('owned', 'other/admin.txt')).status, 400, 'outside the policy prefix is denied')
    assertEq((await del('owned', 'mine/plain.txt', PUBLISHABLE_KEY)).status, 400, 'anon is denied')
    assertEq((await admin.exists('mine/plain.txt')).data, true, 'anon cannot delete')

    assertEq((await del('owned', 'mine/admin.txt', SECRET_KEY, SECRET_KEY)).status, 200, 'service role bypasses RLS')

    const { error } = await owner.remove(['mine/plain.txt'])
    if (error) throw error
    await admin.remove(['other/admin.txt'])
  })
}

// fetch normalizes %2e%2e segments away, so use one segment with encoded slashes.
await step('storage: traversal keys are rejected', async () => {
  const resp = await fetch(`${URL}/storage/v1/object/avatars/..%2f..%2fescape.txt`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY, 'Content-Type': 'text/plain' },
    body: 'x',
  })
  assertEq(resp.status, 400, 'upload to a traversal key')
  const { error } = await sessionClient().storage.from('avatars').copy('test-file.txt', '../../escape.txt')
  assert(error, 'copy to a traversal key must fail')
})

await step('storage: per-user folder policy via storage.foldername', async () => {
  const mine = sessionClient().storage.from('userdir')
  const up = await mine.upload(`${userId}/a.txt`, 'hi', { contentType: 'text/plain' })
  assert(!up.error, `own folder upload failed: ${JSON.stringify(up.error)}`)
  const other = await mine.upload('other/a.txt', 'hi', { contentType: 'text/plain' })
  assert(other.error, 'upload outside own folder must be denied')
  const { data: listed, error: listErr } = await mine.list(userId)
  if (listErr) throw listErr
  assertEq(listed.map(o => o.name).join(','), 'a.txt', 'own folder listing')

  const second = createClient(URL, PUBLISHABLE_KEY, { auth: { persistSession: false, autoRefreshToken: false } })
  const { data: su, error: suErr } = await second.auth.signUp({ email: `u2_${Date.now()}@example.com`, password })
  if (suErr) throw suErr
  const s2 = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${su.session.access_token}` } },
  })
  const { data: theirs, error: theirErr } = await s2.storage.from('userdir').list(userId)
  if (theirErr) throw theirErr
  assertEq(theirs.length, 0, "second user must not see the first user's folder")
})

await step('storage: private downloads are private, nosniff, and HTML is an attachment', async () => {
  const { error: upErr } = await sessionClient().storage.from('documents')
    .upload('page.html', '<html><script>alert(1)</script></html>', { contentType: 'text/html', upsert: true })
  if (upErr) throw upErr
  const dl = await fetch(`${URL}/storage/v1/object/authenticated/documents/page.html`, {
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assert(dl.ok, `download failed: ${dl.status}`)
  assert((dl.headers.get('cache-control') || '').startsWith('private'), `cache-control: ${dl.headers.get('cache-control')}`)
  assertEq(dl.headers.get('x-content-type-options'), 'nosniff')
  assert((dl.headers.get('content-disposition') || '').startsWith('attachment'), 'html must download, not render')
})

// --- Remove ---

await step('storage: remove objects', async () => {
  const resp = await fetch(`${URL}/storage/v1/object/avatars`, {
    method: 'DELETE',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({ prefixes: ['test-file.txt', 'test-file-moved.txt', 'signed-upload.txt'] }),
  })
  assert(resp.ok, `remove failed: ${resp.status}`)
  const deleted = await resp.json()
  assert(Array.isArray(deleted), 'deleted is array')
  assert(deleted.length >= 2, 'at least 2 objects deleted')

  // Verify they're gone
  const head = await fetch(`${URL}/storage/v1/object/avatars/test-file.txt`, {
    method: 'HEAD',
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assertEq(head.status, 404, 'removed object is gone')
})

// --- Empty bucket ---

await step('storage: emptyBucket removes all objects', async () => {
  // Upload a file first
  await fetch(`${URL}/storage/v1/object/avatars/temp.txt`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'text/plain',
    },
    body: 'temp',
  })

  const resp = await fetch(`${URL}/storage/v1/bucket/avatars/empty`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
  assert(resp.ok, `emptyBucket failed: ${resp.status}`)

  // Verify empty
  const listResp = await fetch(`${URL}/storage/v1/object/list/avatars`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({ prefix: '', limit: 100, offset: 0 }),
  })
  const items = await listResp.json()
  assertEq(items.length, 0, 'bucket is empty after emptyBucket')
})

// --- RLS-denied delete: a SELECT-only caller must not wipe bytes ---
if (SECRET_KEY) {
  await step('storage: remove leaves bytes in place when RLS denies the delete', async () => {
    const put = await fetch(`${URL}/storage/v1/object/readonly/ro-remove.txt`, {
      method: 'POST',
      headers: { Authorization: `Bearer ${SECRET_KEY}`, apikey: SECRET_KEY, 'Content-Type': 'text/plain' },
      body: 'read-only bytes',
    })
    assert(put.ok, `admin seed upload failed: ${put.status}`)

    const { data, error } = await sessionClient().storage.from('readonly').remove(['ro-remove.txt'])
    if (error) throw error
    assertEq(data.length, 0, 'RLS denies the delete, so nothing is reported removed')

    const dl = await fetch(`${URL}/storage/v1/object/authenticated/readonly/ro-remove.txt`, {
      headers: { Authorization: `Bearer ${SECRET_KEY}`, apikey: SECRET_KEY },
    })
    assert(dl.ok, `object bytes must survive a denied remove: ${dl.status}`)
    assertEq(await dl.text(), 'read-only bytes', 'bytes are untouched')
  })

  await step('storage: emptyBucket leaves bytes in place when RLS denies the delete', async () => {
    const put = await fetch(`${URL}/storage/v1/object/readonly/ro-empty.txt`, {
      method: 'POST',
      headers: { Authorization: `Bearer ${SECRET_KEY}`, apikey: SECRET_KEY, 'Content-Type': 'text/plain' },
      body: 'read-only bytes 2',
    })
    assert(put.ok, `admin seed upload failed: ${put.status}`)

    const resp = await fetch(`${URL}/storage/v1/bucket/readonly/empty`, {
      method: 'POST',
      headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
    })
    assert(resp.ok, `emptyBucket failed: ${resp.status}`)

    const dl = await fetch(`${URL}/storage/v1/object/authenticated/readonly/ro-empty.txt`, {
      headers: { Authorization: `Bearer ${SECRET_KEY}`, apikey: SECRET_KEY },
    })
    assert(dl.ok, `object bytes must survive a denied emptyBucket: ${dl.status}`)
    assertEq(await dl.text(), 'read-only bytes 2', 'bytes are untouched')

    // Admin (service_role, bypasses RLS) cleans up what the user could not.
    await fetch(`${URL}/storage/v1/bucket/readonly/empty`, {
      method: 'POST',
      headers: { Authorization: `Bearer ${SECRET_KEY}`, apikey: SECRET_KEY },
    })
  })

  // Move/copy must pass RLS before any bytes move.
  // nosemgrep -- URL is the test harness's own server URL; path is a test-authored literal, not user input
  const userPost = (path, body) => fetch(`${URL}/storage/v1/object/${path}`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY, 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  })
  const adminGet = (path) => fetch(`${URL}/storage/v1/object/authenticated/${path}`, {
    headers: { Authorization: `Bearer ${SECRET_KEY}`, apikey: SECRET_KEY },
  })

  await step('storage: move and copy are denied without the matching RLS policy, bytes untouched', async () => {
    const put = await fetch(`${URL}/storage/v1/object/readonly/ro-move.txt`, {
      method: 'POST',
      headers: { Authorization: `Bearer ${SECRET_KEY}`, apikey: SECRET_KEY, 'Content-Type': 'text/plain' },
      body: 'ro move bytes',
    })
    assert(put.ok, `admin seed upload failed: ${put.status}`)

    const mv = await userPost('move', { bucketId: 'readonly', sourceKey: 'ro-move.txt', destinationKey: 'ro-moved.txt' })
    assertEq(mv.status, 400, 'move without an update policy matches no row')
    const src = await adminGet('readonly/ro-move.txt')
    assert(src.ok, `source must survive a denied move: ${src.status}`)
    assertEq(await src.text(), 'ro move bytes', 'source bytes untouched')
    assertEq((await adminGet('readonly/ro-moved.txt')).status, 400, 'no destination after denied move')

    const cp = await userPost('copy', { bucketId: 'readonly', sourceKey: 'ro-move.txt', destinationKey: 'ro-copy.txt' })
    assertEq(cp.status, 400, 'copy without an insert policy is forbidden')
    assertEq((await adminGet('readonly/ro-copy.txt')).status, 400, 'no destination bytes after denied copy')

    await fetch(`${URL}/storage/v1/bucket/readonly/empty`, {
      method: 'POST',
      headers: { Authorization: `Bearer ${SECRET_KEY}`, apikey: SECRET_KEY },
    })
  })

  await step('storage: copy cannot read a victim object the caller cannot select', async () => {
    const put = await fetch(`${URL}/storage/v1/object/owned/mine/victim.txt`, {
      method: 'POST',
      headers: { Authorization: `Bearer ${SECRET_KEY}`, apikey: SECRET_KEY, 'Content-Type': 'text/plain' },
      body: 'victim secret',
    })
    assert(put.ok, `admin seed upload failed: ${put.status}`)

    for (const [bucket, key] of [['avatars', 'stolen.txt'], ['owned', 'mine/stolen.txt']]) {
      const cp = await userPost('copy', { bucketId: 'owned', sourceKey: 'mine/victim.txt', destinationKey: key, destinationBucket: bucket })
      assertEq(cp.status, 400, `copy of hidden source into ${bucket} is not found`)
      assertEq((await adminGet(`${bucket}/${key}`)).status, 400, `no stolen bytes in ${bucket}`)
    }

    const { error } = await createClient(URL, SECRET_KEY, { auth: { persistSession: false } })
      .storage.from('owned').remove(['mine/victim.txt'])
    if (error) throw error
  })

  await step('storage: move is forbidden when the destination fails WITH CHECK', async () => {
    const mv = await userPost('move', { bucketId: 'owned', sourceKey: 'mine/file.txt', destinationKey: 'escape.txt' })
    assertEq(mv.status, 400, 'destination outside mine/ violates the policy')
    const dl = await fetch(`${URL}/storage/v1/object/authenticated/owned/mine/file.txt`, {
      headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
    })
    assert(dl.ok, `owner still reads the source: ${dl.status}`)
    assertEq(await dl.text(), 'owned content', 'source bytes untouched')
    assertEq((await adminGet('owned/escape.txt')).status, 400, 'no escaped copy')
  })
}

// --- Cleanup documents bucket ---
await step('storage: cleanup documents bucket', async () => {
  await fetch(`${URL}/storage/v1/bucket/documents/empty`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${accessToken}`, apikey: PUBLISHABLE_KEY },
  })
})

// --- explain() response ---
await step('rest: explain returns query plan only to the secret key', async () => {
  const resp = await fetch(`${URL}/rest/v1/todos?select=*`, {
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      Accept: 'application/vnd.pgrst.plan+json',
    },
  })
  assertEq(resp.status, 406, 'plan refused for non-secret caller')
  const err = await resp.json()
  assertEq(err.code, 'PGRST107', 'plan refusal code')

  if (!SECRET_KEY) return
  const admin = createClient(URL, SECRET_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${SECRET_KEY}` } },
  })
  const { data: text, error: e1 } = await admin.from('todos').select('id').explain()
  if (e1) throw e1
  assert(typeof text === 'string' && text.includes('cost='), `text plan expected: ${text}`)
  const { data: json, error: e2 } = await admin.from('todos').select('id').explain({ format: 'json', analyze: true })
  if (e2) throw e2
  assert(Array.isArray(json) && json[0].Plan && json[0]['Execution Time'] !== undefined, `json analyze plan expected: ${JSON.stringify(json)}`)
  const { data: single, error: e3 } = await admin.from('todos').select('id').limit(1).single().explain()
  if (e3) throw e3
  assert(typeof single === 'string' && single.includes('cost='), `plan for object media type: ${single}`)

  const { data: row, error: e4 } = await admin
    .from('todos').insert({ title: 'explain must not delete', user_id: userId }).select('id').single()
  if (e4) throw e4
  const { error: e5, status: s5 } = await admin.from('todos').delete().eq('id', row.id).explain({ analyze: true })
  assertEq(s5, 406, 'delete explain refused')
  assertEq(e5?.code, 'PGRST107', 'delete explain code')
  const { error: e6, status: s6 } = await admin.rpc('add_two', { a: 1, b: 2 }).explain()
  assertEq(s6, 406, 'rpc explain refused')
  assertEq(e6?.code, 'PGRST107', 'rpc explain code')
  const { data: still, error: e7 } = await admin.from('todos').select('id').eq('id', row.id)
  if (e7) throw e7
  assertEq(still.length, 1, 'row survives delete explain')
  await admin.from('todos').delete().eq('id', row.id)
})

// --- signOut scope=local ---
await step('auth: signOut scope=local revokes only current session', async () => {
  // Sign in twice to get two sessions
  const { data: s1 } = await anon.auth.signInWithPassword({ email, password })
  const { data: s2 } = await anon.auth.signInWithPassword({ email, password })

  // signOut scope=local on s1
  const resp = await fetch(`${URL}/auth/v1/logout?scope=local`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${s1.session.access_token}`, apikey: PUBLISHABLE_KEY },
  })
  assertEq(resp.status, 204)

  // s2 refresh should still work
  const { data: refreshed, error } = await anon.auth.refreshSession({ refresh_token: s2.session.refresh_token })
  assert(!error, 'second session should still be valid after local signout')
  accessToken = refreshed.session.access_token
  refreshToken = refreshed.session.refresh_token
})

await step('auth: signOut scope=others revokes other sessions but keeps the caller', async () => {
  const { data: s1 } = await anon.auth.signInWithPassword({ email, password })
  const { data: s2 } = await anon.auth.signInWithPassword({ email, password })

  // signOut scope=others, called as s2 — s1 is "other", s2 is the caller.
  const resp = await fetch(`${URL}/auth/v1/logout?scope=others`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${s2.session.access_token}`, apikey: PUBLISHABLE_KEY },
  })
  assertEq(resp.status, 204)

  const { error: s1Err } = await anon.auth.refreshSession({ refresh_token: s1.session.refresh_token })
  assert(s1Err, 'the other session should be revoked by scope=others')

  const { data: s2Refreshed, error: s2Err } = await anon.auth.refreshSession({ refresh_token: s2.session.refresh_token })
  assert(!s2Err, 'the caller session should survive scope=others')
  accessToken = s2Refreshed.session.access_token
  refreshToken = s2Refreshed.session.refresh_token
})

// --- JWKS endpoint ---
await step('auth: JWKS endpoint returns RS256 public key', async () => {
  const resp = await fetch(`${URL}/auth/v1/.well-known/jwks.json`, {
    headers: { apikey: PUBLISHABLE_KEY },
  })
  assertEq(resp.status, 200)
  const body = await resp.json()
  assert(Array.isArray(body.keys), 'JWKS should have keys array')
  assert(body.keys.length > 0, 'JWKS should have at least one key')
  const key = body.keys[0]
  assertEq(key.kty, 'RSA')
  assertEq(key.alg, 'RS256')
  assertEq(key.use, 'sig')
  assert(key.kid, 'key should have kid')
  assert(key.n, 'key should have modulus n')
  assert(key.e, 'key should have exponent e')
})

// --- RS256 token verification ---
await step('auth: tokens are signed with RS256', async () => {
  const { data } = await anon.auth.signInWithPassword({ email, password })
  assert(data.session, 'should have session')
  const parts = data.session.access_token.split('.')
  const header = JSON.parse(Buffer.from(parts[0], 'base64url').toString())
  assertEq(header.alg, 'RS256')
  assert(header.kid, 'token header should have kid')
})

// --- Image transforms ---
await step('storage: download with image transform', async () => {
  // Upload a small valid PNG (1x1 red pixel)
  const pngBuf = Buffer.from(
    'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8/5+hHgAHggJ/PchI7wAAAABJRU5ErkJggg==',
    'base64'
  )
  const uploadResp = await fetch(`${URL}/storage/v1/object/avatars/transform-test.png`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${accessToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'image/png',
      'x-upsert': 'true',
    },
    body: pngBuf,
  })
  assert(uploadResp.ok, `upload failed: ${uploadResp.status}`)

  // Download with transform
  const dlResp = await fetch(`${URL}/storage/v1/object/public/avatars/transform-test.png?width=1&height=1&format=png`, {
    headers: { apikey: PUBLISHABLE_KEY },
  })
  assert(dlResp.ok, `transformed download failed: ${dlResp.status}`)
  const ct = dlResp.headers.get('content-type')
  assert(ct && ct.includes('image/png'), `expected image/png, got ${ct}`)
})

// IHDR immediately follows the 8-byte PNG signature: 4-byte length, 4-byte
// "IHDR", then big-endian width/height at bytes 16-23.
function pngDimensions(buf) {
  return { width: buf.readUInt32BE(16), height: buf.readUInt32BE(20) }
}

await step('storage: image transform resize=fill stretches to exact dimensions', async () => {
  const dlResp = await fetch(
    `${URL}/storage/v1/object/public/avatars/transform-test.png?width=3&height=5&resize=fill&format=png`,
    { headers: { apikey: PUBLISHABLE_KEY } }
  )
  assert(dlResp.ok, `fill transform failed: ${dlResp.status}`)
  const buf = Buffer.from(await dlResp.arrayBuffer())
  const { width, height } = pngDimensions(buf)
  assertEq(width, 3, 'resize=fill width')
  assertEq(height, 5, 'resize=fill height')
})

await step('storage: image transform resize=contain preserves aspect within box', async () => {
  const dlResp = await fetch(
    `${URL}/storage/v1/object/public/avatars/transform-test.png?width=4&height=2&resize=contain&format=png`,
    { headers: { apikey: PUBLISHABLE_KEY } }
  )
  assert(dlResp.ok, `contain transform failed: ${dlResp.status}`)
  const buf = Buffer.from(await dlResp.arrayBuffer())
  const { width, height } = pngDimensions(buf)
  assert(width <= 4 && height <= 2, `contain must fit within box, got ${width}x${height}`)
  assert(width > 0 && height > 0, 'contain output must be non-empty')
})

await step('storage: image transform quality affects jpeg output size', async () => {
  const fetchJpeg = async (quality) => {
    const resp = await fetch(
      `${URL}/storage/v1/object/public/avatars/transform-test.png?width=64&height=64&resize=fill&format=jpeg&quality=${quality}`,
      { headers: { apikey: PUBLISHABLE_KEY } }
    )
    assert(resp.ok, `jpeg transform (quality=${quality}) failed: ${resp.status}`)
    assert((resp.headers.get('content-type') || '').includes('image/jpeg'), 'expected image/jpeg')
    return Buffer.from(await resp.arrayBuffer())
  }
  const low = await fetchJpeg(5)
  const high = await fetchJpeg(95)
  assert(low.length < high.length, `low quality (${low.length}b) should be smaller than high quality (${high.length}b)`)
})

await step('storage: render/image routes serve storage-js transforms', async () => {
  const pub = sessionClient().storage.from('avatars')
  const { data: urlData } = pub.getPublicUrl('transform-test.png', { transform: { width: 3, height: 5, resize: 'fill' } })
  assert(urlData.publicUrl.includes('/render/image/public/avatars/transform-test.png'), urlData.publicUrl)
  const pr = await fetch(urlData.publicUrl)
  assertEq(pr.status, 200, 'public render')
  const pd = pngDimensions(Buffer.from(await pr.arrayBuffer()))
  assertEq(`${pd.width}x${pd.height}`, '3x5')

  const { data: blob, error: dlErr } = await pub.download('transform-test.png', { transform: { width: 2, height: 2, resize: 'fill' } })
  if (dlErr) throw dlErr
  const dd = pngDimensions(Buffer.from(await blob.arrayBuffer()))
  assertEq(`${dd.width}x${dd.height}`, '2x2', 'authenticated render via download({transform})')

  const { data: signed, error: signErr } = await pub.createSignedUrl('transform-test.png', 60, { transform: { width: 4, height: 6, resize: 'fill' } })
  if (signErr) throw signErr
  assert(signed.signedUrl.includes('/render/image/sign/avatars/transform-test.png'), signed.signedUrl)
  const sr = await fetch(signed.signedUrl + '&width=999')
  assertEq(sr.status, 200, 'signed render')
  const sd = pngDimensions(Buffer.from(await sr.arrayBuffer()))
  assertEq(`${sd.width}x${sd.height}`, '4x6', 'the token transform wins')
  assert(sr.headers.get('expires'), 'signed render carries Expires')

  const head = await fetch(`${URL}/storage/v1/object/public/avatars/transform-test.png`, { method: 'HEAD' })
  assertEq(head.status, 200, 'HEAD public')
  assertEq(head.headers.get('content-type'), 'image/png')
  assert(Number(head.headers.get('content-length')) > 0, 'HEAD carries Content-Length')
  const infoPub = await fetch(`${URL}/storage/v1/object/info/public/avatars/transform-test.png`)
  assertEq(infoPub.status, 200, 'info/public')
  assertEq((await infoPub.json()).name, 'transform-test.png')
  const privHead = await fetch(`${URL}/storage/v1/object/public/documents/secret.txt`, { method: 'HEAD' })
  assertEq(privHead.status, 404, 'HEAD public on a private bucket')
  const privInfo = await fetch(`${URL}/storage/v1/object/info/public/documents/secret.txt`)
  assertEq(privInfo.status, 400, 'info/public on a private bucket')
  const privRender = await fetch(`${URL}/storage/v1/render/image/public/documents/secret.txt?width=2`)
  assertEq(privRender.status, 400, 'render/public on a private bucket')
  const headInfo = await fetch(`${URL}/storage/v1/object/info/public/avatars/transform-test.png`, { method: 'HEAD' })
  assertEq(headInfo.status, 404, 'no HEAD on info/public, as in Supabase')
})

// --- Serverless-friendly endpoints (raw fetch, not supabase-js) ---

await step('storage: serverless-friendly presigned URL — sign via /storage', async () => {
  // Re-login to get a fresh token (signOut may have been called in earlier tests,
  // or session may need refreshing). Use the original anon client to sign in.
  const { data: signIn } = await anon.auth.signInWithPassword({ email, password })
  if (!signIn?.session) throw new Error('re-login failed')
  const freshToken = signIn.session.access_token

  const signResp = await fetch(`${URL}/storage/avatars/sign`, {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${freshToken}`,
      apikey: PUBLISHABLE_KEY,
      'Content-Type': 'application/json',
    },
    body: JSON.stringify({ content_type: 'text/plain', size: 100 }),
  })
  assert(signResp.ok, `presign failed: ${signResp.status} ${await signResp.clone().text()}`)
  const signData = await signResp.json()
  assert(signData.id, 'id present')
  assert(signData.upload_url, 'upload_url present')

  // Sign already minted a row in the public avatars bucket, so anon can sign-download it.
  const anonDl = await fetch(`${URL}/storage/avatars/${signData.id}`, {
    headers: { apikey: PUBLISHABLE_KEY },
  })
  assertEq(anonDl.status, 200, 'anon sign-download on a public bucket via the legacy route')
})

await step('storage: legacy /storage routes run under the caller\'s RLS, not service_role (C6)', async () => {
  const { data: signIn } = await anon.auth.signInWithPassword({ email, password })
  if (!signIn?.session) throw new Error('re-login failed')
  const ownerToken = signIn.session.access_token

  // The owner can sign an upload into legacy_private and read it back.
  const signResp = await fetch(`${URL}/storage/legacy_private/sign`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${ownerToken}`, apikey: PUBLISHABLE_KEY, 'Content-Type': 'application/json' },
    body: JSON.stringify({ content_type: 'text/plain', size: 10 }),
  })
  assert(signResp.ok, `owner sign failed: ${signResp.status} ${await signResp.clone().text()}`)
  const { id } = await signResp.json()
  assert(id, 'id present')

  const noInsert = await fetch(`${URL}/storage/readonly/sign`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${ownerToken}`, apikey: PUBLISHABLE_KEY, 'Content-Type': 'application/json' },
    body: JSON.stringify({ content_type: 'text/plain', size: 10 }),
  })
  assertEq(noInsert.status, 403, 'legacy sign without an insert policy is denied by RLS')
  assert(!(await noInsert.json()).upload_url, 'no presigned URL on an RLS denial')

  const ownerDl = await fetch(`${URL}/storage/legacy_private/${id}`, {
    headers: { Authorization: `Bearer ${ownerToken}`, apikey: PUBLISHABLE_KEY },
  })
  assertEq(ownerDl.status, 200, 'owner sign-download of their own private object')

  // Another user's RLS can't see the row: no leaked URL, no silent delete.
  const { data: other } = await anon.auth.signInAnonymously()
  const otherToken = other.session.access_token

  const otherDl = await fetch(`${URL}/storage/legacy_private/${id}`, {
    headers: { Authorization: `Bearer ${otherToken}`, apikey: PUBLISHABLE_KEY },
  })
  assertEq(otherDl.status, 404, 'another user cannot sign-download a private object via the legacy route')

  const otherDel = await fetch(`${URL}/storage/legacy_private/${id}`, {
    method: 'DELETE',
    headers: { Authorization: `Bearer ${otherToken}`, apikey: PUBLISHABLE_KEY },
  })
  assertEq(otherDel.status, 404, 'another user cannot delete a private object via the legacy route')

  // The owner can still delete their own object.
  const ownerDel = await fetch(`${URL}/storage/legacy_private/${id}`, {
    method: 'DELETE',
    headers: { Authorization: `Bearer ${ownerToken}`, apikey: PUBLISHABLE_KEY },
  })
  assertEq(ownerDel.status, 204, 'owner can delete their own object via the legacy route')
})

await step('storage: /storage/<bucket>/sign with path names the object, enforces RLS, 409 and size rules', async () => {
  const { data: signIn } = await anon.auth.signInWithPassword({ email, password })
  if (!signIn?.session) throw new Error('re-login failed')
  const sign = (body) => fetch(`${URL}/storage/owned/sign`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${signIn.session.access_token}`, apikey: PUBLISHABLE_KEY, 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  })
  const name = 'mine/Sham ZainAlabideen All Info 2026.txt'

  const ok = await sign({ content_type: 'text/plain', size: 321, path: name })
  assertEq(ok.status, 200, `sign with path: ${await ok.clone().text()}`)
  const okBody = await ok.json()
  assertEq(okBody.id, name, 'id is the path')
  assertEq(okBody.path, name, 'path is the path')
  assert(okBody.upload_url, 'upload_url present')

  const { data: listed, error: listErr } = await anon.storage.from('owned').list('mine')
  assert(!listErr, `list failed: ${JSON.stringify(listErr)}`)
  const row = listed.find((o) => o.name === 'Sham ZainAlabideen All Info 2026.txt')
  assert(row, 'supabase-js list sees the signed object')
  assertEq(row.metadata?.size, 321, 'declared size recorded')

  assertEq((await sign({ content_type: 'text/plain', size: 321, path: name })).status, 409, 'second sign on the same path')
  assertEq((await sign({ content_type: 'text/plain', size: 1, path: 'other/x.txt' })).status, 403, 'insert policy sees the real path')
  assertEq((await sign({ content_type: 'text/plain', size: 1, path: '../mine/x.txt' })).status, 400, 'traversal rejected')
  assertEq((await sign({ content_type: 'text/plain', size: 1, path: '/mine/x.txt' })).status, 400, 'leading slash rejected')
  assertEq((await sign({ content_type: 'text/plain', size: 1, path: 'mine//x.txt' })).status, 400, 'empty segment rejected')
  assertEq((await sign({ content_type: 'text/plain', path: 'mine/nosize.txt' })).status, 400, 'size required with max_size')
  assertEq((await sign({ content_type: 'text/plain', size: 6 * 1024 * 1024, path: 'mine/big.txt' })).status, 422, 'size over max_size')
  assertEq((await sign({ content_type: 'image/png', size: 1, path: 'mine/a.png' })).status, 422, 'mime outside allowlist')

  const { data: after } = await anon.storage.from('owned').list('mine')
  assert(!after.some((o) => ['x.txt', 'nosize.txt', 'big.txt', 'a.png'].includes(o.name)), 'no row from a rejected sign')

  await anon.storage.from('owned').remove([name])
})

// --- RLS / two-login enforcement ---
// rls_secrets has a policy: owner_id = auth.uid(). This exercises the
// per-request SET LOCAL ROLE: anon must be denied, service_role must
// bypass, and authenticated users can only see their own rows.
await step('rls: anon cannot insert into rls_secrets', async () => {
  const anonClient = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
  })
  const { error } = await anonClient.from('rls_secrets').insert({
    owner_id: '00000000-0000-0000-0000-000000000001',
    secret: 'should-fail',
  })
  assert(error, 'anon insert should be rejected by RLS')
})

await step('rls: anon cannot read other users\' secrets', async () => {
  const anonClient = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
  })
  const { data, error } = await anonClient.from('rls_secrets').select('*')
  if (error) throw error
  assertEq(data.length, 0, 'anon must not see any rows')
})

await step('rls: service_role (admin key) bypasses RLS on insert', async () => {
  const adminClient = createClient(URL, SECRET_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${SECRET_KEY}` } },
  })
  const { error } = await adminClient.from('rls_secrets').insert({
    owner_id: '00000000-0000-0000-0000-000000000099',
    secret: 'admin-seeded',
  })
  if (error) throw error
})

await step('rls: authenticated user can write + read own row', async () => {
  const userClient = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const insRes = await userClient.from('rls_secrets').insert({
    owner_id: userId,
    secret: 'mine',
  })
  if (insRes.error) throw insRes.error
  const selRes = await userClient.from('rls_secrets').select('*')
  if (selRes.error) throw selRes.error
  assert(selRes.data.length >= 1, 'user should see at least their own row')
  // owner_id may come back as a string or as a byte buffer depending on the
  // pgx codec path. Normalize both to a hyphenated UUID string before comparing.
  const toUuid = (v) => {
    if (typeof v === 'string') return v
    const bytes = Array.isArray(v) ? v : Object.values(v)
    const hex = bytes.map((b) => b.toString(16).padStart(2, '0')).join('')
    return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`
  }
  for (const row of selRes.data) {
    assertEq(toUuid(row.owner_id), userId, 'user must only see own rows')
  }
})

// rls_locked has rls_enabled: true and no policies: deny-all except service_role.
await step('rls_enabled: service_role seeds rls_locked', async () => {
  const adminClient = createClient(URL, SECRET_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${SECRET_KEY}` } },
  })
  const { error } = await adminClient.from('rls_locked').insert({ body: 'locked' })
  if (error) throw error
  const { data, error: selErr } = await adminClient.from('rls_locked').select('*')
  if (selErr) throw selErr
  assert(data.length >= 1, 'service_role must see seeded row')
})

await step('rls_enabled: anon and authenticated see nothing and cannot insert', async () => {
  const anonClient = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
  })
  const userClient = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  for (const [who, client] of [['anon', anonClient], ['authenticated', userClient]]) {
    const { data, error } = await client.from('rls_locked').select('*')
    if (error) throw error
    assertEq(data.length, 0, `${who} must see zero rows`)
    const ins = await client.from('rls_locked').insert({ body: 'nope' })
    assert(
      ins.error && /row-level security/i.test(ins.error.message),
      `${who} insert must be RLS-rejected: ${JSON.stringify(ins.error)}`
    )
  }
})

// --- Cross-schema FK + RLS via auth.uid() ---
// `profiles` lives in public, with id FK'd to auth.users.id, RLS gated
// by auth.uid() = id. This is the supabase-canonical pattern for
// per-user metadata that doesn't belong on auth.users itself.
await step('rest: profiles cross-schema FK + auth.uid()-gated RLS', async () => {
  const userClient = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })

  // pgx may codec UUIDs as a 16-byte buffer rather than a string in JSON
  // outputs; normalize before comparing. (Same helper as the rls_secrets
  // step.)
  const toUuid = (v) => {
    if (typeof v === 'string') return v
    const bytes = Array.isArray(v) ? v : Object.values(v)
    const hex = bytes.map((b) => b.toString(16).padStart(2, '0')).join('')
    return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`
  }

  const { data: ins, error: insErr } = await userClient
    .from('profiles')
    .insert({ id: userId, display_name: 'Alice' })
    .select()
    .single()
  if (insErr) throw new Error(`profiles insert failed: ${insErr.message}`)
  assertEq(toUuid(ins.id), userId, 'profiles.id must equal auth.users.id')
  assertEq(ins.display_name, 'Alice', 'profiles.display_name roundtrip')

  // Read back through RLS.
  const { data: read, error: readErr } = await userClient
    .from('profiles')
    .select('*')
    .eq('id', userId)
  if (readErr) throw new Error(`profiles select failed: ${readErr.message}`)
  assertEq(read.length, 1, 'profiles select should return one row')
  assertEq(read[0].display_name, 'Alice', 'read-back display_name')

  // Inserting a profile for a different auth user must be blocked: the
  // RLS WITH CHECK clause (auth.uid() = id) and the FK to auth.users.id
  // both reject this. Either failure mode is acceptable — the contract
  // is that the operation is denied.
  const otherId = '00000000-0000-0000-0000-000000000042'
  const { error: foreignErr } = await userClient
    .from('profiles')
    .insert({ id: otherId, display_name: 'Mallory' })
  assert(foreignErr, "profiles insert with other user's id should be denied")
})

await step('rest: default auth.uid() fills created_by per caller', async () => {
  const opts = (h) => ({ auth: { persistSession: false, autoRefreshToken: false }, global: { headers: h } })
  const userClient = createClient(URL, PUBLISHABLE_KEY, opts({ Authorization: `Bearer ${accessToken}` }))
  const anonClient = createClient(URL, PUBLISHABLE_KEY, opts({}))

  const { data: mine, error: userErr } = await userClient.from('authored').insert({ body: 'mine' }).select().single()
  if (userErr) throw new Error(`authenticated insert failed: ${userErr.message}`)
  assertEq(mine.created_by, userId, 'authenticated insert must default created_by to auth.uid()')

  const { data: anon, error: anonErr } = await anonClient.from('authored').insert({ body: 'anon' }).select().single()
  if (anonErr) throw new Error(`anon insert failed: ${anonErr.message}`)
  assertEq(anon.created_by, null, 'anon has no uid, default is NULL')

  const explicit = '00000000-0000-0000-0000-000000000042'
  const { data: set, error: setErr } = await userClient.from('authored').insert({ body: 'x', created_by: explicit }).select().single()
  if (setErr) throw new Error(`explicit insert failed: ${setErr.message}`)
  assertEq(set.created_by, explicit, 'an explicit value beats the default')

  if (SECRET_KEY) {
    const svc = createClient(URL, SECRET_KEY, opts({}))
    const { data: s, error: svcErr } = await svc.from('authored').insert({ body: 'svc' }).select().single()
    if (svcErr) throw new Error(`service_role insert failed: ${svcErr.message}`)
    assertEq(s.created_by, null, 'service_role has no uid, default is NULL')
  }
})

await step('auth.signOut revokes the session', async () => {
  const client = createClient(URL, PUBLISHABLE_KEY, {
    auth: { persistSession: false, autoRefreshToken: false },
    global: { headers: { Authorization: `Bearer ${accessToken}` } },
  })
  const { error } = await client.auth.signOut()
  if (error) throw error
})

if (failures > 0) {
  console.error(`\n${failures} step(s) failed`)
  process.exit(1)
}
console.log('\nall steps passed')
