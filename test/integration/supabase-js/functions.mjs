// supabase.functions.invoke() against a running server with echo and fail functions.
import assert from 'node:assert/strict'
import { createClient, FunctionsHttpError } from '@supabase/supabase-js'

const client = createClient(process.env.INSTANCEZ_URL, process.env.INSTANCEZ_PUBLISHABLE_KEY, {
  auth: { persistSession: false, autoRefreshToken: false },
})

const post = await client.functions.invoke('echo', { body: { name: 'ada' } })
assert.equal(post.error, null)
assert.deepEqual(post.data, { method: 'POST', body: { name: 'ada' } })

const get = await client.functions.invoke('echo', { method: 'GET' })
assert.equal(get.error, null)
assert.equal(get.data.method, 'GET')

const failed = await client.functions.invoke('fail')
assert.equal(failed.data, null)
assert.ok(failed.error instanceof FunctionsHttpError)
assert.equal(failed.error.context.status, 418)

const missing = await client.functions.invoke('nope')
assert.ok(missing.error instanceof FunctionsHttpError)
assert.equal(missing.error.context.status, 404)

console.log('functions.invoke ok')
