---
title: Storage
description: File upload and download with local or S3 backends. Bucket policies enforced by RLS.
---

Buckets are declared in `instancez.yaml`. Objects are stored locally or in S3. Authorization is enforced by RLS policies using the same `auth.uid()` helpers available on your own tables.

## Declaring buckets

```yaml
storage:
  avatars:
    public: true
    max_size: 5MB
    types:
      - image/*
    rls:
      - operations: [select]
        using: "auth.uid() IS NOT NULL"
      # Each user writes only under <their user id>/.
      - operations: [insert]
        with_check: "name LIKE auth.uid()::text || '/%'"
      - operations: [update]
        using: "name LIKE auth.uid()::text || '/%'"
        with_check: "name LIKE auth.uid()::text || '/%'"
      - operations: [delete]
        using: "name LIKE auth.uid()::text || '/%'"

  documents:
    public: false
    max_size: 10MB
    rls:
      # Private per-user folders: <user id>/<file>.
      - operations: [select, insert, update, delete]
        using: "name LIKE auth.uid()::text || '/%'"
        with_check: "name LIKE auth.uid()::text || '/%'"
```

| Key | Type | Description |
|---|---|---|
| `public` | bool | When `true`, anyone can download an object via `/storage/v1/object/public/<bucket>/<path>`; that route skips RLS, as in Supabase. It grants no `select`: listing, `exists`, `info`, signing, update and delete still follow `rls`. |
| `max_size` | string | Maximum object size. Accepts `KB`, `MB`, `GB` suffixes. Omit to use the default 50MB limit on self-hosted `/storage/v1` uploads. On Instancez Cloud this does not lift the ~4.5MB cap on uploads that pass through the server; see [Choosing an upload method](#choosing-an-upload-method). On `POST /storage/<bucket>/sign`, `size` is required when `max_size` is set. |
| `types` | list | Allowed MIME types. Wildcards supported (`image/*`). Omit to allow all types. |
| `rls` | list | RLS policies on `storage.objects`. Same syntax as table RLS. |

Buckets exist only in `instancez.yaml`. To add, change or delete a bucket, edit the file and deploy it. Deleting a bucket from the file does not delete its stored files.

## Bucket operations

| supabase-js call | Supported | Behavior |
|---|---|---|
| `listBuckets()` | Yes | Lists every bucket in `instancez.yaml` to any signed-in user or the secret key. |
| `getBucket(id)` | Yes | Returns `id`, `name` and `public`. An unknown bucket is an error. |
| `emptyBucket(id)` | Yes | Removes the objects the caller's `select` and `delete` policies allow. An unknown bucket is an error. |
| `createBucket()` | No | Returns HTTP 400, code `not_supported`. Declare the bucket under `storage:`. |
| `updateBucket()` | No | Returns HTTP 400, code `not_supported`. Change `public`, `max_size`, `types` or `rls` in the file. |
| `deleteBucket()` | No | Returns HTTP 400, code `not_supported`. Remove the bucket from the file. |

All six need a user token or the secret key. The publishable key alone is refused. `created_at` and `updated_at` in bucket responses are the time of the request, not when the bucket was added.

`storage.objects` is one table shared by every bucket, so a bucket's policies are scoped to `bucket_id` under the hood. A restrictive policy (`type: restrictive`, see [RLS](/build/rls/)) only narrows access within its own bucket — it never affects other buckets' rows.

## Using from a Supabase client

instancez exposes the same storage API as Supabase. Any Supabase client library works — examples below use `@supabase/supabase-js`:

```js
// Upload
await supabase.storage.from('avatars').upload(`${user.id}/photo.png`, file)
await supabase.storage.from('avatars').upload(`${user.id}/photo.png`, file, { upsert: true })

// Upload with user metadata, returned by info()
await supabase.storage.from('avatars').upload(`${user.id}/photo.png`, file, { metadata: { alt: 'me' } })

// Public URL (public buckets), optionally resized
const { data } = supabase.storage.from('avatars').getPublicUrl(`${user.id}/photo.png`)
const { data } = supabase.storage.from('avatars').getPublicUrl(`${user.id}/photo.png`, { transform: { width: 200 } })

// Signed URL (private buckets, expires in seconds)
const { data } = await supabase.storage.from('documents').createSignedUrl(`${user.id}/report.pdf`, 3600)
// Same, but the browser saves it as a file
const { data } = await supabase.storage.from('documents').createSignedUrl(`${user.id}/report.pdf`, 3600, { download: 'q3.pdf' })

// Signed URL for a resized image
const { data } = await supabase.storage.from('documents').createSignedUrl(`${user.id}/scan.png`, 3600, { transform: { width: 400 } })

// List one folder level, or page through every key
const { data } = await supabase.storage.from('avatars').list('', { limit: 100 })
const { data } = await supabase.storage.from('avatars').listV2({ prefix: 'users/', with_delimiter: true })

// Delete
await supabase.storage.from('avatars').remove([`${user.id}/photo.png`])
```

Uploading to an existing path without `upsert: true` returns a 409 error.

`list()` is index-bounded through a generated `name_lower` column that boot adds to `storage.objects`, with two indexes. The rewrite takes an exclusive lock, so each boot step runs with an 8s statement timeout and boot skips both when the table is over 128 MB or locked while boot reads its size (a warning includes the SQL). Tables under 128 MB can still time out on slow disks, so run the SQL when the warning appears. A concurrent first boot may wait for another instance's heal, bounded by the heal timeout. Without the column, `list()` still returns the same results. It seeks the index on the first letters of the prefix and reads every object under those letters, so cost follows the seeked letters, not the whole prefix; an empty or very short prefix on a large bucket is slow. On a large table, run this in a quiet window (drop an `INVALID` index first):

```sql
ALTER TABLE storage.objects ADD COLUMN name_lower TEXT COLLATE "C" GENERATED ALWAYS AS (lower(name)) STORED;
CREATE INDEX CONCURRENTLY IF NOT EXISTS objects_bucket_name_c_idx ON storage.objects (bucket_id, name COLLATE "C");
CREATE INDEX CONCURRENTLY IF NOT EXISTS objects_bucket_name_lower_c_idx ON storage.objects (bucket_id, name_lower, (name COLLATE "C"));
```

Signed URLs are authorized when they are created, not when they are redeemed. `createSignedUrl` checks the bucket's `select` policy before returning a download URL, and `createSignedUploadUrl` checks the `insert` policy before returning an upload token. If you cannot read or write an object directly, you cannot get a signed URL for it either. Redeeming the token needs no further auth (the token is the grant), so the check happens when the URL is minted.

`createSignedUrls` runs the same `select` check for each path, up to 1000 paths per call: an empty list or more than 1000 returns 400. Paths you can't read come back with an `error` and a null `signedURL`. Expiry is capped at 7 days (604800 seconds), matching the S3 presign limit. Larger values are clamped, and zero or negative values default to one hour.

A signed download URL looks like Supabase's: the API returns a relative `signedURL` of `/object/sign/<bucket>/<path>?token=...`, and supabase-js turns it into `<api url>/storage/v1/object/sign/...`. Opening it needs no apikey or JWT. The token is bound to that bucket, path and expiry, so it can't read any other object, and a signed upload token can't be used in its place. A tampered, expired or mismatched token returns 400 `invalid_token`; an object deleted since signing returns 404. The path match is case-sensitive; a trailing or doubled slash is cleaned first, so it still reads the signed object and nothing else. `download: true` sends `Content-Disposition: attachment`, and `download: 'name'` adds the filename, quoted or RFC 2231-encoded as needed so it can't inject headers. On S3, the URL answers with a 302 to a presigned S3 URL that lasts at most 60 seconds (never past the token's own expiry), so the bytes don't pass through instancez. On the local provider, instancez streams the object. Rotating the JWT signing key invalidates every outstanding signed download URL, the same as signed upload tokens. Callers get 400 and must request a new URL. `createSignedUrl(path, exp, { transform })` returns `/render/image/sign/...`; the transform is bound into the token, so changing `width`/`height` on the URL has no effect, and a transform token can't be redeemed at `/object/sign`. A signed render streams through instancez and sends `Expires` instead of `Cache-Control`.

`createSignedUploadUrl`'s response `url` includes `?token=`, which is where supabase-js reads it from. `upload`, `update` and signed uploads store storage-js `metadata` (multipart field or `x-metadata` header) as the object's user metadata. Every write replaces it, and a write without metadata stores `{}`, as in Supabase. Malformed metadata returns 400 `invalid_metadata`, and more than 1 MiB returns 413. `copy` carries it over. `bucket.info(path)` returns Supabase's shape: `metadata` is the user metadata, and `created_at`, `updated_at` and `last_modified` are ISO 8601. It is served at `/object/info/<bucket>/<path>` (also reachable as `/object/info/authenticated/<bucket>/<path>`); `info/authenticated/<bucket>` with no path returns 400. Bucket names `public`, `sign`, `authenticated`, `info`, `upload`, `list`, `move` and `copy` fail validation, since the storage router reads them as `/object/<segment>` routes.

### What each operation checks

A row must be visible under a `select` policy before `update` or `delete` can find it: Postgres checks the `WHERE` clause that locates a row against `select`, separately from the write's own policy. So most operations below need `select` plus the listed policy, not the listed policy alone. This applies to public buckets too: as in Supabase, `public: true` grants no `select` policy.

| Operation | Policy that must allow it |
|---|---|
| `remove`, `emptyBucket` | `select` and `delete` on each object. An object you can't see or delete is dropped from the batch silently, with no error and no count; its bytes are kept. `emptyBucket` isn't admin-only: it removes what your `select`+`delete` policies allow, as in Supabase. |
| `DELETE /object/<bucket>/<path>` | Same policies as `remove`, one key: 200 `Successfully deleted`, 403 when RLS denies, 404 when missing. `?versionId` is ignored (no object versioning). |
| `move` | `select` and `update` on the source row, with the destination passing `with_check`. **A policy that grants `update` but not `delete` still lets a caller move an object, which removes the source, same as a delete.** A hidden or missing source returns 404 (unlike `remove`, this fails loudly). Moving onto an existing object returns 409. |
| `copy` | `select` on the source and `insert` on the destination. Copying onto an existing destination object also needs `update` on that row, since copy always upserts. The caller owns the copy. |
| `update` (PUT) | `select` and `update` on the existing object. A hidden or missing object returns 404, like `move`. |

Error statuses follow Supabase storage. Wherever this page says a `/storage/v1` call returns 403, 404 or 409, the HTTP status is 400 and the JSON body carries the number as `statusCode` (`"403"`, `"404"`, `"409"`) plus a `code` (`AccessDenied`, `NoSuchKey`, `NoSuchBucket`, `ResourceAlreadyExists`). supabase-js reads `error.statusCode` and `error.message`. `HEAD` object requests still answer with the plain status.

A request with only the publishable key runs as `anon` under the bucket's `rls:` policies, as in Supabase. That covers list, list-v2, info, exists, sign (single and batch), download, upload, update, `createSignedUploadUrl`, remove, move and copy. A policy that doesn't check `auth.uid()` (such as `using: "true"`) admits guests. A bucket without `rls:` gives `anon` nothing and never queries the database: `list()` returns `[]`, reads and signs return 404 (`createSignedUrls` gives each path an `error`), writes return 403, `remove` returns `[]`, and move or copy touching that bucket returns 404. `emptyBucket` and the bucket routes still need a user JWT. Keys are validated before the access check, so a malformed key returns 400 even where the object would be 404.

A project that declares no `rls:` on any bucket leaves `storage.objects` RLS off entirely: signed-in operations run on route-level auth alone, with no per-row check. Only the `public/` GET routes and signed-URL redemption (`GET /object/sign/...` and `/render/image/sign/...`, where the token is the grant) skip auth.

Object keys with a `..` segment, a NUL byte, or nothing at all return 400 on the single-object routes (upload, download, sign, info, move, copy, delete), as `invalid_key`. `remove` drops bad keys from its batch silently instead; `createSignedUrls` reports a per-path `error` instead of failing the whole call.

A direct upload (`upload`/`update`) checks RLS twice, in this order: the MIME check runs first, then an early probe (a short, always-rolled-back transaction) runs your `insert`/`update` policy with `size = 0` (the real size isn't known until the body is read), so a `with_check` policy that requires `size > 0` rejects every upload with 403. Only after the probe passes does the body spool to a temporary file, and the real write transaction runs last, re-checking RLS when it writes the metadata row. A signed upload (`uploadToSignedUrl`) checks RLS only once, when `createSignedUploadUrl` mints the token; redemption runs as `service_role` and does not check again, since the token itself is the grant. That mint-time probe uses `size = 0` and an empty content type, so a `with_check` policy bounding either `size` or `mime` rejects every `createSignedUploadUrl` call, the same gotcha as the direct-upload probe above.

The server needs a writable temp directory sized for concurrent uploads × `max_size` (on Lambda, that's `/tmp`). `uploadToSignedUrl` enforces the same bucket MIME allowlist (422) and `max_size` (413) as a normal upload, and returns 500 if the metadata write fails after the bytes are stored.

### Per-user folders and ownership

`storage.foldername(name)`, `storage.filename(name)` and `storage.extension(name)` work in bucket policies with Supabase's signatures. `owner` (uuid) and `owner_id` (text) are read-only aliases of `uploaded_by`, so policies written for Supabase carry over.

```yaml
storage:
  avatars:
    rls:
      - operations: [select, insert, update, delete]
        using: "(storage.foldername(name))[1] = auth.uid()::text"
        with_check: "(storage.foldername(name))[1] = auth.uid()::text"
```

Bucket policies also accept `owner: uploaded_by` as a shorthand for `uploaded_by = auth.uid()`. Other columns are rejected there.

On a database that already has `storage.objects`, the first policy that mentions `owner` or `owner_id` adds those columns, which rewrites the table once under an exclusive lock, with no size or time limit, and blocks storage traffic until it finishes. On a large table, add the columns yourself in a maintenance window first; the migration then skips them:

```sql
ALTER TABLE storage.objects
  ADD COLUMN owner UUID GENERATED ALWAYS AS (uploaded_by) STORED,
  ADD COLUMN owner_id TEXT GENERATED ALWAYS AS (uploaded_by::text) STORED;
```

They are not added to API responses.

### Downloads

If an object's row exists but the local provider's file is gone, downloads return 404 `not_found`; other read errors return 500.

`HEAD /object/public/<bucket>/<path>` returns `Content-Type`, `Content-Length`, `Last-Modified` and `Cache-Control` (plus `ETag` when the object has one) without the body. `GET /object/info/public/<bucket>/<path>` returns the info JSON for a public bucket, skipping RLS like the public download. Both return 404 for a private or missing bucket, and `HEAD` on `info/public` is 404, as in Supabase.

For an object served by instancez (every `/object/...` route, including a signed URL on the local provider), the response sends `X-Content-Type-Options: nosniff`. Only the `public/` route sends `Cache-Control: public, max-age=3600`; every other route, including an authenticated download of a public bucket, sends `Cache-Control: private, max-age=3600`, since RLS on that route can still be per-caller. HTML, SVG, XML, JavaScript and `multipart/*` responses are sent with `Content-Disposition: attachment`, so an uploaded page can't run script on your API's origin. On S3, the presigned URL a signed URL redirects to asks S3 to send the same `Content-Type`, `Content-Disposition` (attachment for HTML/SVG/XML/JS/multipart, or whatever `download` asked for) and `Cache-Control` (private unless the bucket is public). The 302 itself carries `nosniff`, but S3 has no override for `X-Content-Type-Options`, so the S3 response the browser renders doesn't. Every download route also honors `?download` and `?download=<name>`, which is how `getPublicUrl(path, { download })` works.

### Image transformations

Served at `/object/public/...?width=`, `/render/image/public/...`, `/render/image/authenticated/...` (RLS) and `/render/image/sign/...`. `format` accepts `origin`, `png`, `jpeg`. A signed transform also rejects `quality` outside 20-100 and `resize` other than `cover`, `contain` or `fill` with 400 `invalid_transform`.

`width` and `height` accept 1-2500. Larger values are clamped, and negative values return 400. The source image must be 25MB or smaller and 50 megapixels or fewer, or the request returns 413.

## Storage providers

### Local (default)

```yaml
providers:
  storage:
    type: local
    path: ./uploads   # optional, defaults to ./uploads
```

### S3-compatible

Works with AWS S3, Cloudflare R2, MinIO, Tigris, and any S3-compatible service.

```yaml
providers:
  storage:
    type: s3
    bucket: "${MY_S3_BUCKET}"
    region: "${MY_S3_REGION}"
    access_key_id: "${MY_S3_ACCESS_KEY_ID}"
    secret_access_key: "${MY_S3_SECRET_ACCESS_KEY}"
    endpoint: ""   # optional: set for non-AWS endpoints (e.g. Cloudflare R2)
```

### Google Cloud Storage

Uses Application Default Credentials (Workload Identity on GKE and Cloud Run); no keys or HMAC secrets. Signed URLs are signed through the IAM Credentials `signBlob` API, so the service account needs `roles/iam.serviceAccountTokenCreator` on itself and object access on the bucket.

```yaml
providers:
  storage:
    type: gcs
    bucket: "${MY_GCS_BUCKET}"
```

Browser uploads and downloads through signed URLs need CORS on the bucket, because signed URLs use the XML API endpoints and IAM plus a valid signature do not satisfy the browser check:

```json
[{"origin": ["https://app.example.com"], "method": ["GET", "PUT"], "responseHeader": ["Content-Type"], "maxAgeSeconds": 3600}]
```

Apply it with `gcloud storage buckets update gs://BUCKET --cors-file=cors.json`. Drop `GET` if downloads never go through signed URLs.

Set `INSTANCEZ_GCS_SIGNER_EMAIL` only when the signing service account cannot be auto-detected (for example local development with user credentials). `region`, `access_key_id`, `secret_access_key` and `endpoint` are ignored.

## Choosing an upload method

| Method | Goes through the server? | Size limit | Use when |
|---|---|---|---|
| `storage.from(b).upload()` | Yes | ~4.5MB on Instancez Cloud (Lambda 6MB payload cap, base64); `max_size` / `max_body_size` on self-host | small files (avatars, thumbnails) |
| `createSignedUploadUrl` + `uploadToSignedUrl` | Yes (redeem is proxied) | same as above | you need supabase-js compatibility, not bigger files |
| `POST /storage/<bucket>/sign` then `PUT` | No, straight to S3 | S3's limit (5GB single PUT) and `max_size` | PDFs, scans, video, anything that may exceed ~4MB on Cloud |

On Instancez Cloud, apps run on AWS Lambda behind a Function URL in buffered mode. AWS rejects request bodies over 6MB before the app sees them, and base64 encoding leaves about 4.5MB for the file. `max_size`, `server.max_body_size` and `timeouts.*` cannot raise this, so the 50MB default does not apply to uploads proxied through the server on Cloud.

**Failure signature.** The browser shows a failed or hung `POST`, the engine logs a preflight `OPTIONS` but no `POST`, and there is no timeout in the logs. That is the 6MB cap: switch to the direct upload below.

## Direct upload (S3)

With the S3 or GCS provider, upload straight to S3 without routing bytes through instancez. Call `POST /storage/<bucket>/sign` for a presigned URL, then `PUT` the file to it.

| Body field | Description |
|---|---|
| `content_type` | Required. Checked against the bucket's `types`. The `PUT` must send the same `Content-Type`. |
| `size` | File size in bytes. On S3 it is signed into the URL, so S3 rejects a `PUT` of any other length. Required when the bucket sets `max_size`; must not exceed it (422). Without `max_size` it may be omitted, but then the upload length is not bounded. |
| `path` | Optional object name, such as `${patient_id}/scan.pdf`. Same rules as `/storage/v1` keys, but stricter: no leading slash, `..`, `.`, empty segments or trailing slash (400), and at most 1024 bytes with the bucket name. Spaces and unicode are fine. Omit it to get a random id. |

An existing object at `path` returns 409. Send `x-upsert: true` to replace it. The bucket's `insert` policy is checked against the real `path`, so rules on `name` apply. The response is `{ "id", "path", "upload_url" }`; `id` and `path` are the object name.

```js
const path = `${patientId}/${file.name}`
const { upload_url } = await fetch(`${apiUrl}/storage/records/sign`, {
  method: 'POST',
  headers: { apikey, Authorization: `Bearer ${jwt}`, 'Content-Type': 'application/json' },
  body: JSON.stringify({ content_type: file.type, size: file.size, path }),
}).then(r => r.json())

await fetch(upload_url, { method: 'PUT', headers: { 'Content-Type': file.type }, body: file })

// Normal supabase-js from here on
const { data: files } = await supabase.storage.from('records').list(patientId)
const { data: blob } = await supabase.storage.from('records').download(path)
```

The URL works for 15 minutes. The row is recorded when the URL is signed, with the declared `size`. The local and GCS providers ignore `size`, so `max_size` is not enforced on direct uploads there; only S3 signs the length. A URL that is never used leaves a row without bytes until you delete it.

**CORS.** Instancez Cloud's uploads bucket allows any origin; access is gated by presigned URLs and the bucket is private. On self-hosted S3, add a CORS rule that allows `PUT, GET, HEAD` from your app's origin.

Use `GET /storage/<bucket>/<id>` to get a presigned download URL later.

These serverless-compatible `/storage/<bucket>` endpoints run as the calling user, so the bucket's RLS policies apply: `insert` to sign an upload, `select` to sign a download (except on a public bucket, where anyone can sign a download, like `/object/public`; `/storage/v1` signing has no such exception and always follows `rls:`), and `select` plus `delete` to delete (the `DELETE ... RETURNING` under RLS needs `select` to find the row, the same as `remove`). An object you can't see returns 404. A request with a present but invalid `Authorization: Bearer` token gets 401, even against a public bucket's download route: a bad token is always an error, not a silent fall-back to anonymous access.

## What's next

- [RLS](/build/rls/) — write the policies that gate `storage.objects` access
- [Functions](/build/functions/) — process uploads server-side with `ctx.serviceClient`

