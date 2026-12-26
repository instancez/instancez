---
title: Supabase SDK Compatibility
description: Which Supabase client SDK features instancez supports.
---

instancez implements the Supabase wire protocol. Any official Supabase SDK works against it — with the gaps noted below.

For how this compares with other backends, see [backends that work with supabase-js unchanged](https://instancez.ai/blog/supabase-js-compatible-backends/) and [Supabase alternatives](https://instancez.ai/blog/supabase-alternatives/).

## supabase-js feature matrix

| Feature | Status | Notes |
|---|---|---|
| **Database — `supabase.from()`** | ✅ Full | `select`, `insert`, `update`, `upsert`, `delete`. All PostgREST filter operators (`eq`, `neq`, `gt`, `gte`, `lt`, `lte`, `like`, `ilike`, `is`, `in`, `contains`, `containedBy`, `overlaps`, …). Embeds (`!inner`, `!left`, FK hints, many-to-many through junction tables, 300 `PGRST201` when ambiguous). `order`, `limit`, `offset`, Range-header pagination with PostgREST's statuses: 206 for a partial counted page, 416 `PGRST103` past the end (`data` and `count` are `null`). `Prefer: return`, `count`, `resolution`, `missing`, `max-affected`, `tx`. `.single()` on insert, upsert, update and delete returns 406 `PGRST116` and rolls back unless exactly one row is affected. Row values serialized like PostgREST (`to_json`), see [Value formats](/build/querying/#value-formats). CSV responses (`Accept: text/csv`). HEAD requests. The secret key can use `.explain()` (text or JSON, with `analyze`, `verbose`, `settings`, `buffers`, `wal`) on reads. The plan runs in a transaction that is always rolled back. Other callers get 406 `PGRST107`. `.explain()` on insert, upsert, update, delete and rpc returns 406 `PGRST107` for every caller, the secret key included, and nothing runs. |
| **Auth — `supabase.auth.*`** | ⚠️ No phone or SMS | Email + password, magic link / OTP, anonymous sign-in, session refresh, `updateUser`, `resetPasswordForEmail`, identity linking/unlinking (`linkIdentity` needs the frontend on the API's origin, see [Auth](/build/auth/)), PKCE. |
| **OAuth — `signInWithOAuth`** | ⚠️ Google, GitHub and Apple only | The `provider` field accepts `google`, `github` and `apple`. Other providers return a 400. Apple is configured in YAML only. |
| **OAuth — `signInWithIdToken`** | ⚠️ Google and Apple only | Reads `id_token` like GoTrue (`token` also works). Verifies the token against the provider's keys, with `nonce` (a token that has one needs one in the request, and the reverse). Google compares it raw. Apple compares the claim to the hex SHA-256 of the request nonce. Apple takes several audiences in `client_id` (comma-separated) for iOS bundle IDs. |
| **Auth Admin — `supabase.auth.admin.*`** | ✅ Full | `createUser`, `listUsers` (paginated), `getUserById`, `updateUserById`, `deleteUser`, `inviteUserByEmail`, `generateLink`, `signOut` (user), `deleteFactor`. |
| **MFA — `supabase.auth.mfa.*`** | ⚠️ TOTP only | `enroll`, `challenge`, `verify`, `challengeAndVerify`, `unenroll`, `listFactors` and `getAuthenticatorAssuranceLevel` all work for TOTP, with Supabase's `aal`/`amr` JWT claims. Phone/SMS factors are not supported. |
| **Storage — `supabase.storage.*`** | ⚠️ Buckets are YAML-only | RLS expressions can use `storage.foldername()`, `storage.filename()`, `storage.extension()` and the `owner` / `owner_id` columns. Upload (with `metadata`), download, move, copy, remove (batch and `DELETE /object/<bucket>/<path>`, 403 when RLS denies, 404 when missing, sent as HTTP 400 with the number in the body's `statusCode`, like Supabase), `list`, `listV2`, `info`, `exists`. Guest (publishable-key) calls run as `anon` under the bucket's `rls:`, as in Supabase. Public URLs. Signed URLs (download, with the `download` or `transform` option, and upload). `/render/image/{public,authenticated,sign}` serve `transform` URLs. `listBuckets`, `getBucket` and `emptyBucket` work. `createBucket`, `updateBucket` and `deleteBucket` are not supported: buckets are declared in `instancez.yaml`. See [Bucket operations](/build/storage/#bucket-operations). Image transforms: resize (`cover`, `contain`, `fill`), quality, format (`jpeg`, `png`); WebP and AVIF output are not supported. Transform limits match Supabase: 1-2500px, 25MB and 50MP sources. |
| **Edge Functions — `supabase.functions.invoke()`** | ⚠️ Node.js, not Deno | Calls code functions at `/functions/v1/<name>`. |
| **RPC — `supabase.rpc()`** | ✅ Full | Calls SQL functions declared under `rpc:` in `instancez.yaml`. setof results take filters, embeds and aggregates like tables. |
| **Type generation — `supabase gen types`** | ⚠️ TypeScript only, differences listed | `inz gen types` writes a `Database` type and `Constants` for `createClient<Database>()` from the yaml, with no database needed. See [TypeScript types](/build/types/). |
| **Realtime — `supabase.channel()`** | ⚠️ Supported, differences listed | See the [Realtime](#realtime) matrix below. |

## Realtime

The harness runs supabase-js 2.120.0 against `inz serve` and `inz gateway`. See the [Realtime guide](/build/realtime/).

| Feature | Status | Notes |
|---|---|---|
| `postgres_changes` | ✅ Supported | INSERT, UPDATE, DELETE, `*`, filters (`eq`, `neq`, `lt`, `lte`, `gt`, `gte`, `in`, `like`, `ilike`, `match`, `imatch`, `is`, `isdistinct`), `select` columns, RLS per subscriber. Turned on per table with `realtime: true`, not a publication. |
| Broadcast over WebSocket | ✅ Supported | `self`, `ack`, binary payloads, `persist`. |
| Broadcast over REST | ✅ Supported | `POST /realtime/v1/api/broadcast` and `.../broadcast/:topic/events/:event`, so `httpSend` works. |
| Persisted broadcast and replay | ✅ Supported | `realtime.messages`, 72 hour retention, `config.broadcast.replay`. |
| Presence | ✅ Supported | `track`, `untrack`, `sync`, `join`, `leave`, several devices per key. |
| Private channels | ✅ Supported | Policies live in `realtime.policies`, not as SQL on `realtime.messages`. |
| `setAuth` token refresh | ✅ Supported | Policies are re-checked on refresh. |
| `supabase_realtime` publication, `REPLICA IDENTITY` | ⚠️ Replaced | Use `realtime: true` and `old: full`. |
| Writes outside `inz serve` | ❌ Not emitted | `psql` and other direct connections emit nothing. |

Differences from Supabase Realtime:

- Changes are captured inside `inz serve`, not read from the write-ahead log. Only writes through the REST API, `rpc` and code functions emit events, so writes from `psql`, migrations or other services connected to the database do not.

- Permanent join denials send `phx_close` after the error, so the client does not retry. Retryable errors, such as an expired token at join, do not.
- A publishable key passed as `access_token` downgrades the connection to `anon`.
- `messages_per_second` is applied to REST broadcast. WebSocket sends use a fixed per-socket limit of 100 per second with a burst of 1000, and the excess waits.
- Events from separate transactions are not guaranteed to arrive in commit order.
- Filters use Go RE2 for `match` and `imatch`, and compare text bytewise (C collation).
- DELETE events on RLS tables carry only the primary key in `old`, and DELETE filters only see primary key columns. This holds with `old: full`.
- Without `old: full`, a DELETE filter on a non-key column never matches.
- `realtime.send` swallows only policy denials. Other errors fail the call. It also rejects an empty topic or an event outside 1 to 255 bytes.
- Filters on `json`, `jsonb` and array columns support only `eq`, `neq` and `is`. A filter is capped at 8192 bytes.
- An `rpc` write is captured only when some table has `realtime` on or the rpc body contains `realtime.`. `GET` rpc is never captured.
- Binary sends from SQL use `realtime.send_binary(...)`, not an overload of `realtime.send`.
- Gateway queue overflow closes the whole socket with code 1008, not just the channel. The client reconnects and rejoins.
- A table with `realtime: true` costs about 10 to 12 percent on very large bulk UPDATEs, from the row-level trigger that gives exact old and new rows.

## Auth behavior differences from GoTrue

instancez's auth server matches Supabase's GoTrue on the wire, with a few deliberate differences:

- A banned user gets 403 `user_banned` on every path, including the password grant. GoTrue returns 400 there and 403 elsewhere.
- A TOTP code is rejected if its 30-second step was already used on that factor, even within the normal replay window GoTrue allows.
- Linking an OAuth identity to an account that has a password but isn't verified is refused (422 `email_exists`). GoTrue strips the password and links instead; on an instance with `verify_email: false`, every password user is unverified, so GoTrue's behavior would silently drop their password.
- `/otp` with `allow_signup: false` returns an empty 200 for an unknown address, not GoTrue's 422, so the response never reveals whether the account exists.
- With `allow_signup: false`, `/signup` and first-time `signInWithIdToken` return 422 `signup_disabled` (the browser OAuth callback redirects with `unexpected_failure`), and anonymous sign-in off returns 422 `anonymous_provider_disabled` when signup is allowed, as in GoTrue. Earlier releases returned 403.
- `/otp` and `/recover` return a silent empty 200 on a repeat within 60 seconds, so neither reveals whether the account exists. `/resend` instead returns 429 `over_email_send_rate_limit` on the same cooldown — matching GoTrue, but inconsistent with instancez's own `/otp` and `/recover`.
- An access token issued before a ban or a password change stays valid until it expires; it isn't revoked early.
- JWTs are only accepted if signed `RS256` or `HS256`.

## REST behavior differences from PostgREST

- CSV cells differ from PostgREST's CSV; see [CSV output](/build/querying/#csv-output). `rpc` ignores `Accept: text/csv`.
- Rows from `Accept: text/csv`, `application/geo+json` and RPC calls with `count=exact` list keys in alphabetical order, not select order.

## Direct storage upload (no SDK needed)

When using the S3 provider, you can bypass the SDK entirely and upload files straight to S3 via a presigned URL — useful in serverless environments where routing bytes through the server is expensive:

```js
// Get a presigned upload URL
const { id, upload_url } = await fetch('/storage/avatars/sign', {
  method: 'POST',
  headers: { Authorization: `Bearer ${jwt}`, 'Content-Type': 'application/json' },
  body: JSON.stringify({ content_type: file.type, size: file.size, path: `${userId}/${file.name}` }), // path is optional
}).then(r => r.json())

// Upload directly to S3 — instancez is not in this path
await fetch(upload_url, { method: 'PUT', headers: { 'Content-Type': file.type }, body: file })
```

Uploads through `supabase.storage.upload()` are proxied and capped at about 4.5MB on Instancez Cloud. This direct flow is the way past that cap. See [Storage](/build/storage/#choosing-an-upload-method) for the full spec.

The integration test suite runs `@supabase/supabase-js` against a live instancez instance on every commit. If you find a gap, [open an issue](https://github.com/instancez/instancez/issues).
