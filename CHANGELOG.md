# Changelog

All notable changes to instancez are recorded here. The format follows [Keep a Changelog](https://keepachangelog.com/), and the project aims to follow [semantic versioning](https://semver.org/).

## [Unreleased]

### Changed

- Dashboard: every page shares one column width and header. Table and bucket tabs sit on a card. `@instancez/console` exports `PageContainer` and `PageHeader`. CORS origins moved from the Project page to Auth.
- Realtime: a limit the YAML leaves out now takes the operator's `INSTANCEZ_REALTIME_CAP_*` value when one is set, instead of the built-in default.

## [0.0.21] - 2026-12-21

### Added

- Realtime: supabase-js `channel()` now works. Postgres changes (`realtime: true` on a table), broadcast over WebSocket and REST including binary payloads, persisted broadcasts with replay, presence, private channels through `realtime.policies`, and `setAuth` token refresh. It runs inside `inz serve` with no extra setup. See the Realtime guide.
- `inz gateway`: a standalone WebSocket gateway for serverless or many-socket deployments, configured with `INSTANCEZ_GATEWAY_UPSTREAM` and `INSTANCEZ_GATEWAY_MASTER_SECRET`. `inz gateway secret --host <host>` prints the `INSTANCEZ_REALTIME_GATEWAY_SECRET` value for a project's serve.
- Helm chart: `realtime.enabled` and an optional gateway Deployment (`realtime.gateway.*`).
- Realtime metrics on `/metrics` and realtime spans in OTel traces.
- `realtime-chat` template.
- Dashboard: a Realtime switch on each table turns postgres_changes on or off (writes realtime: true).
- `inz vet` realtime rules: `realtime-no-pk`, `realtime-rls-disabled`, `realtime-old-full-rls` and `realtime-policy-always-true`.
- `inz doctor` checks the realtime setup, including that a gateway URL comes with a gateway secret.
- Realtime uses its own database pool (`INSTANCEZ_REALTIME_DB_POOL_MAX`, default 8, opened on first use), so realtime load no longer starves REST and vice versa.
- Realtime dispatches changes after the HTTP response by default (`INSTANCEZ_REALTIME_DISPATCH_MODE`, sync on Lambda), keeping per-table order; `INSTANCEZ_REALTIME_DISPATCH_QUEUE` and `INSTANCEZ_REALTIME_DISPATCH_TIMEOUT` bound it.
- Queued realtime deliveries for a table are folded into one (`INSTANCEZ_REALTIME_DISPATCH_BATCH`, default 500 rows), which keeps write throughput up when many subscribers listen.
- Metric `instancez_realtime_dispatch_dropped_total` counts dropped dispatches and `instancez_realtime_dispatch_queued` gauges the queue.
- `INSTANCEZ_REALTIME_LEASE_TTL` (default 30s, was a fixed 60s), `INSTANCEZ_REALTIME_SWEEP_INTERVAL` and `INSTANCEZ_REALTIME_BINDING_CACHE_TTL`; sockets on a crashed gateway now leave presence in up to 45s.
- Metric `instancez_realtime_drain_errors_total` counts realtime capture drains that failed and were skipped.
- `INSTANCEZ_GATEWAY_HEARTBEAT_TIMEOUT`, `INSTANCEZ_GATEWAY_IDLE_TIMEOUT` and `INSTANCEZ_GATEWAY_OUTBOUND_QUEUE`.

### Changed

- Presence track and untrack take one database statement.
- Go 1.26.11 or newer is required to build from source (was 1.26.10), and release binaries build with it. It fixes CVE-2026-97054, a net/http denial of service.
- Breaking, rename any table that declares `schema: realtime`. The `realtime` schema is now reserved and managed by the migrator, like `auth` and `storage`.
- Size values such as storage `max_size` now accept a `B` suffix. `max_size: "10B"` means 10 bytes.
- `inz serve` no longer logs the single-replica warning. Several replicas work; with in-process gateways set the same `INSTANCEZ_REALTIME_GATEWAY_SECRET` on each.
- Every database transaction starts in one round trip instead of two, and writes to realtime tables commit and hand off their changes in one round trip.
- Realtime channel joins take one database statement instead of about ten.
- Each realtime socket no longer preallocates a 1024-slot outbound buffer (about 64 KiB less per socket).

## [0.0.20] - 2026-11-25

### Added

- Dashboard SQL editor: Postgres syntax errors are underlined as you type (parsed in the browser with libpg_query, loaded on first use), a Format button and Shift+Alt+F format the query, and Ctrl/Cmd+Enter or Run executes the selection or the statement under the cursor. Tab indents or accepts a suggestion. Tables, columns and functions autocomplete with their types and are colored by kind. Results show timing, sort by column, copy a cell or row, and the draft is kept in the browser.
- Dashboard Overview: connection examples now cover JS/TS, Python, Dart, Swift, Kotlin and Go, with syntax highlighting, and long lines wrap instead of scrolling.
- Dashboard background: a dot grid that lights up near the cursor.

### Changed

- Dashboard sidebar: Auth, Users and the Advisor (formerly Security) page sit under Security, and Project moves under Manage.

## [0.0.19] - 2026-11-25

### Changed

- Storage errors for a missing object or bucket, an RLS denial and a duplicate now return HTTP 400, as Supabase storage does. The body's `statusCode` still carries `"404"`, `"403"` or `"409"` and `code` is `NoSuchKey`, `NoSuchBucket`, `AccessDenied` or `ResourceAlreadyExists`. supabase-js is unaffected, but a raw HTTP client that checks the status must read `statusCode` from the body. `HEAD` object requests keep their plain status.

### Fixed

- A request to a table that does not exist now returns 404 `PGRST205` instead of a plain-text 404.
- Calling an RPC with an argument it does not declare now returns 404 `PGRST202`, as PostgREST does, instead of 400.
- `.in('col', [])` now returns `[]` instead of a 400 or a wrong match.

## [0.0.18] - 2026-11-24

### Changed

- Changing or removing a `check` that references other columns now fails the migration with an error naming the constraint, instead of leaving the old constraint in force. Drop it with `ALTER TABLE ... DROP CONSTRAINT <name>` and redeploy; the migration continues once it is gone.

## [0.0.17] - 2026-11-23

### Changed

- `inz cloud deploy` no longer uploads `INSTANCEZ_ENV_*` secrets by default. Pass `--push-secrets` to send them (they overwrite cloud secrets of the same name, with a confirmation unless `--yes`). Without the flag it names the local secrets it left unsent. Scripts that relied on the automatic push must add the flag.
- `inz cloud deploy` uploads all of `functions/` (not just entry files), except `node_modules` and dotfiles, and fails before uploading when a relative import has no matching file.
- `inz validate` rejects `min`/`max` on non-numeric fields (they produced `col <= N`, which failed at migrate time). Use `check: "char_length(col) <= N"` for text.
- Bucket names may contain hyphens (`brand-logos`) and start with a digit.
- Storage write denials now say `new row violates row-level security policy`, and storage error bodies carry Supabase's `code` (`NoSuchKey`, `NoSuchBucket`, `AccessDenied`). Statuses are unchanged.

### Added

- `INSTANCEZ_DB_POOL_MAX` lowers the request pool (never raises it) so hosts can keep all instances inside a database role's connection limit. A configured pool `min` above `max` is clamped to `max`, and the owner pool now releases its connections after 10s idle instead of holding them for the request pool's idle timeout.
- `inz init --no-functions`, `--no-env-examples` and `--minimal`.
- Unknown-function 404s keep `{"message":"unknown fn"}` and add a `detail` naming the function and the import error when it failed to load.

### Fixed

- Adding a declared foreign key to an existing column skips it when the column already has one, so a migration tool that added the FK itself does not end up with a duplicate.
- `inz cloud site deploy` posted to `/api/mcp` and got 405; it now uses `/mcp`.
- `inz cloud deploy --new` writes `project.cloud.project_id` in place instead of re-serializing the whole yaml.
- `inz dev --port N` kept N on hot reload; functions called back to :8080 after any edit.
- Local storage served SVG objects as `text/plain`; GET now uses the stored mime.
- Auth errors for malformed input no longer expose Go validator text (status and code unchanged).
- Changing `check`, `min`/`max`, `enum`, `pattern`, `unique`, `default` or a foreign key's `on_delete` on an existing column now migrates instead of being ignored.
- `.inz-worker-*` shim files are in the scaffolded `.gitignore`.

## [0.0.16] - 2026-11-21

### Added

- `inz cloud logs` shows recent runtime logs for the linked cloud project (`--minutes`, `--json`).

### Fixed

- `inz vet` no longer fails open on policy expressions nested past 32 levels: they now raise `policy-unanalyzable`.
- `inz vet` finds always-true policies through nested `OR`/`AND`/`NOT`, and for select policies too.
- `inz vet` treats the legacy `current_setting('request.jwt.claim.sub')` and `request.jwt.claims` idioms as caller identity.
- `inz vet` treats `(select auth.uid()) IS NOT NULL` and `auth.jwt() IS NOT NULL` as sign-in checks, not owner scoping, and an rpc that only checks `auth.role()` no longer counts as an identity check.

## [0.0.15] - 2026-11-15

### Fixed

- Storage listing under RLS no longer scans thousands of rows per step on Postgres 14.25, 15.20, 16.16 and 17.12. Those releases stopped pushing the skip-scan seek condition into the index when its right side called non-leakproof functions, so it ran as a filter after the RLS policy. The next seek key is now computed in the select list.

### Added

- Dashboard UX pass: dialogs close on Escape and when their page unmounts, table deletes move to the tables list and other deletes sit in a danger zone, both with typed-name confirm, create dialogs validate names inline, empty states and loading skeletons are consistent, the RLS and Indexes tabs are clearer, Users gets search, a password generator and a row affordance, and Security gains a severity legend and per-finding links.
- The Overview Auth card shows sign-in methods, public sign-up, email confirmation and access token expiry instead of a static "Enabled".
- `POST /storage/<bucket>/sign` accepts an optional `path` to name the object instead of a random id. It uses the `/storage/v1` key rules plus no leading slash, empty segments or keys over 1024 bytes (400), runs the `insert` policy against the real path, returns 409 for an existing object (or replaces it with `x-upsert: true`), and responds with `{id, path, upload_url}`. Without `path` nothing changes.
- `GET` and `DELETE /storage/<bucket>/<id>` accept ids with slashes, so objects created with a nested `path` can be downloaded and deleted.
- The storage docs gain "Choosing an upload method" and state the ~4.5MB cap on server-proxied uploads on Instancez Cloud.
- `gcs://bucket/key` is accepted wherever `s3://` is: `--config`, `--bundle`, `functions_bundle` and `inz bundle --output`. It uses Application Default Credentials; the config version token is the object generation.
- `gcs` storage provider (`providers.storage.type: gcs`) for Google Cloud Storage. It uses Application Default Credentials only (no HMAC keys); signed URLs go through IAM `signBlob`. Reads `bucket`, `INSTANCEZ_STORAGE_KEY_PREFIX` and optional `INSTANCEZ_GCS_SIGNER_EMAIL`.
- `inz cloud site deploy [dir] --site <id|slug>` uploads a built directory as tar.gz to an Instancez Cloud static site. The site comes from `--site`, `$INSTANCEZ_SITE` or `./.instancez/site`. `index.html` must be at the root; limits are 5000 files and 100 MiB. `.git`, `node_modules` and `.DS_Store` are skipped, and `.instancezignore` adds `path.Match` patterns (no `**`, `!` or leading `/`).
- `inz cloud site list` prints each site's id, slug and URL.

### Changed

- Breaking, `inz cloud frontend deploy` is removed; it prints a migration message and exits non-zero. Use `inz cloud site deploy [dir] --site <id|slug>`, which uploads the directory as tar.gz to a static site (site from `--site`, `$INSTANCEZ_SITE` or `./.instancez/site`; `.instancezignore` supported). `inz cloud site list` shows site ids and slugs.
- Breaking, `POST /storage/<bucket>/sign` now requires `size` when the bucket sets `max_size` (400 without it); send `size: file.size`. It also signs the declared `size` as `Content-Length`, so S3 rejects an upload of a different length, and records it in `storage.objects` (was 0). An unsized presigned `PUT` could bypass `max_size`.
- `branch` is no longer sent to the cloud APIs (deploy, preview).

## [0.0.14] - 2026-11-07

### Fixed

- The dashboard table editor now offers `auth.users.id` (was `users.id`, which validation rejects) as a foreign key target, shows existing `auth.users.id` references as selected, and shows the referenced column's type (`uuid` for `auth.users.id`) instead of `bigint` for foreign keys without a type (or `inferred` when the target is unknown, which also clears an explicit type).

### Security

- Upgraded `golang.org/x/net` to 0.62.0, `golang.org/x/crypto` to 0.58.0, `klauspost/compress` to 1.20.3 (GO-2026-6865) and `pgx` to 5.12.0 (GHSA-j38q-h3ph-jjpq, GHSA-95fj-3fxw-g62g). Builds on Go 1.27 clear the standard library advisories. `govulncheck` reachable findings went from 43 to 0. The unreachable `x/crypto` GO-2026-5932 (openpgp) remains, fixed only in a pseudo-version.

### Changed

- Breaking for source builds, Go 1.26.10 or newer is now required (was 1.25). Docker images and CI build with Go 1.27.
- Release binaries are built with Go 1.26.10 because Go 1.27 drops macOS 12, so macOS 12 keeps working.
- Upgraded all Go dependencies (grpc, OpenTelemetry, quic-go, x/image and others).
- Breaking, pgx 5.12 parses connection URLs like libpq: `+` in query values is literal, the userinfo ends at the first `@` (percent-encode `@` in passwords as `%40`), and IPv6 hosts must be bracketed.

## [0.0.13] - 2026-11-06

### Added

- `DELETE /storage/v1/object/<bucket>/<path>` deletes one object like Supabase (403 when RLS denies, 404 when missing).
- `inz validate --use-dsn <dsn> --dry-run-ddl` runs the migration in a transaction that is always rolled back (`lock_timeout` 2s, `statement_timeout` 30s per statement, 2 minutes overall; an in-sync database still gets its rpc bodies checked), so unknown RLS columns and bad rpc bodies fail validation. It exits non-zero on failure and adds `dry_run` to `--json`. Plain `--use-dsn` still only prints the plan.
- Did-you-mean suggestions for unknown YAML keys (`rls_enabeld` suggests `rls_enabled`) and column types (`string` suggests `text`, `timestampz` suggests `timestamptz`).
- A JSON Schema for `instancez.yaml` at `https://docs.instancez.ai/schema/instancez.json`. `inz init` adds the `yaml-language-server` header so editors complete keys and flag unknown ones.
- `inz doctor --json`.
- `inz cloud status --json`.
- `inz db reset` wipes the local database (refuses non-local hosts, asks first unless `--yes`).
- `inz deploy`, `inz login`, `inz status` and the other cloud verbs typed without `cloud` now suggest `inz cloud`.
- `inz validate`, `inz vet`, `inz gen`, `inz serve` and `inz dev` follow `include:`. `inz cloud deploy`, `inz validate --cloud` and `inz bundle` ship one merged file without the `include:` key; configs without `include:` ship unchanged. Shorthands are not expanded by the CLI, so deploying `timestamps` / `owner` to Cloud needs a platform release.
- `inz dev` hot-reloads included files, and the dashboard shows a read-only banner and disables save for configs that use `include:` (`read_only` in the config status, 409 `config_read_only` on save).
- `include:` splits `instancez.yaml` across files (`tables`, `storage`, `rpc`, `functions` fragments, globs allowed in the last path element).
- `owner: <column>` RLS shorthand for `<column> = auth.uid()` on tables and buckets.
- Storage RLS can use `storage.foldername()`, `storage.filename()`, `storage.extension()` and the `owner` / `owner_id` columns of `storage.objects`, matching Supabase.
- `timestamps: true` on a table adds `created_at` and an auto-updated `updated_at`.
- RLS `operations` accepts any combination, e.g. `[insert, update]`.
- `inz vet` rule `bucket-authed-write` flags update/delete storage policies that only check sign-in (the source row or an update's destination).
- `inz vet` `bucket-authed-write` also flags sign-in-only insert policies and sign-in `OR` branches or `CASE` arms, and sign-in `AND`ed with an identity check is not flagged.

### Changed

- `inz validate`, `inz dev`, `inz serve` and `inz bundle` errors carry the real key path, `file:line:column`, plain-language type errors (`expected true or false, got "maybe"`), the duplicate-key path and a `check indentation at line N` hint. Identical errors are shown once, unset variables show where they are used, and `--json` gains `column`.
- `inz dev --embedded-pg` reuses the same Postgres port across runs (stored in `pgdata/.inz-port`, new port if busy) and prints the connection URL in the startup banner.
- `inz bundle` writes `./bundle.tar.gz` by default (was a temp file) and hides npm output unless `npm ci` fails. An empty `--output` is now an error, and the output file is never packed into the bundle. Local bundle files are written with mode 0600.

### Deprecated

- Field-level `ref:` and `on_delete:` never did anything. `inz validate` now warns and the docs no longer list them. Use `foreign_key: {references, on_delete}`.

### Fixed

- `inz` now recognises connection-refused and aborted-upload socket errors on Windows (WSAECONNREFUSED/WSAECONNRESET), so they are classified as expected errors (no crash-report prompt) and aborted uploads return 400.
- A missing non-`INSTANCEZ_ENV_` variable no longer hides every other validation error: `inz validate`/`inz dev` report it with the rest, and `inz serve` reports the namespace error before the missing-variable one. `${VAR}` in a full-line `#` comment no longer fails `inz serve`/`inz bundle`.
- `inz validate` and `inz dev` warn with the key path when an OAuth `client_secret` is empty but `inz serve` requires it. The auth default type error now reads `does not fit column type integer`.
- `inz validate` and `inz dev` now warn when `rls_enabled` is unset on a table with policies (inferred true; removing the last policy turns RLS off). The no-policy warning says RLS is off instead of citing policies.
- Breaking, `inz validate` rejects RLS `using`/`with_check` expressions that can never parse: whitespace-only, unbalanced `(` or quotes, a doubled comparison like `= =`, doubled `AND`/`OR`, or a leading or trailing `AND`/`OR`. Error: `invalid SQL expression: <reason>`. Fix the expression.
- Breaking, `inz validate` rejects a table that declares the same field twice (migrate failed with `column specified more than once`). Remove or rename one.
- Breaking, `inz validate` now rejects foreign keys that fail at migrate: `users.id` with no public `users` table (use `auth.users.id`), a bare `x.col` where `x` has `schema:` set (use `schema.x.col`), `auth.users.<col>` other than `id`/`email` or `storage.objects.<col>` other than `id` (no unique constraint), and a misspelled `auth` or `storage` schema such as `auht.users.id`. Everything inz validate cannot prove wrong only warns: other undeclared or near-miss schemas (with a did-you-mean), tables in a declared schema that the config does not define, and auth/storage tables other than the ones instancez creates.
- `inz doctor` reports a missing or unreachable database once instead of three times, and DSN hints in `inz doctor` / `inz dev` suggest `inz dev --embedded-pg`.
- `inz dev` checks that the HTTP port is free (and that the config is valid) before starting embedded Postgres or installing function dependencies, so these failures show up in seconds.
- `inz dev` hot reload logs every validation error with its path and line, not just a count.
- `inz init` adds `pgdata.runtime/` (embedded Postgres binaries) and `bundle.tar.gz` to `.gitignore`. Existing projects: re-run `inz init` (it only appends missing lines) or add the line by hand.
- Closing the terminal (SIGHUP) now stops `inz dev` and its embedded Postgres instead of leaving Postgres running.
- A second `inz dev --embedded-pg` in the same project now stops with "another inz dev is already using this pgdata directory (Postgres PID N, port P)" instead of suggesting `--reset-pg`, and `--reset-pg` no longer wipes a data directory another `inz dev` is using.
- A hot reload (`inz dev`, `inz serve --watch`) whose migration fails now logs the failure and keeps the running config's functions; it used to log "config reloaded successfully" and load functions from the rejected config.
- `inz --version` / `inz version` show the module version and commit for `go build` and `go install` builds instead of `vdev (unknown)`.
- `inz init --template` and `--list-templates` work offline, using the templates built into inz.
- `inz validate --help` no longer prints NUL bytes in the `--project` line.

### Security

- The `inz init` avatars bucket now lets users upload, replace and delete only files under `<their user id>/`. Before, any signed-in user could overwrite or delete any avatar. Existing projects: copy the new policies from a fresh `inz init`.
- New projects from `inz init` pin zod `^4.6.7` (was `^3.23.8`, affected by GHSA-mrhx-c7xc-m3w5). Existing projects: run `npm install zod@^4.6.7` in `functions/`.
- The embedded dashboard bundle is rebuilt with patched npm dependencies (vite, undici, react-router, postcss, js-yaml, nanoid and others).
- Bumped Go dependencies (x/image, grpc, quic-go, pgx, OpenTelemetry and others) to clear security advisories; a crafted TIFF upload could crash the server through image transforms.

### Documentation

- The interactive demo shows the current `inz init` scaffold, including the owner-scoped `avatars` policies, and a test fails if the demo drifts from it.
- The CLI reference covers `inz cloud frontend deploy`, `inz completion` and `inz validate --cloud`. The root help no longer mentions events.

## [0.0.12] - 2026-11-02

### Added

- `inz --version` prints the same line as `inz version`.
- Column defaults accept `auth.uid()`, `auth.role()`, `auth.email()` and `auth.jwt()` (checked against the column type), so `created_by uuid default auth.uid()` works. The auth helper functions are now created before the tables, and also when a default needs them but the config has no `auth:` block.

### Fixed

- `server.cors` and `server.max_body_size` now apply on config reload (`inz dev` file watch, dashboard save) without a restart.
- The CORS preflight now allows `PUT`, so browser requests to the `PUT /rest/v1/<table>` primary-key upsert are no longer blocked. supabase-js `.upsert()` sends `POST` with `Prefer: resolution=merge-duplicates`, which was never affected.
- A config reload whose migration fails with no last-known-good no longer leaves the failed config live (its CORS and body limit applied to requests), and now reports drift.
- The singular-object `Accept` check keeps quoted commas and escaped quotes in media-type parameters together and ignores `q` values above 1, `NaN` and `Inf`.
- `inz dev` no longer creates an empty `functions/` folder. It starts watching when the folder appears, including after you delete and recreate it.
- `inz validate` loads `.development.env`, and `inz validate` / `inz dev` warn about an unset `${INSTANCEZ_ENV_*}` (using an empty value) instead of failing, so a new OAuth block no longer needs a placeholder secret. `inz serve` and `inz bundle` stay strict.
- `client_secret` is optional for `google` and `apple` (`signInWithIdToken` needs none); `inz validate` warns that the redirect sign-in flow does.
- `signInWithIdToken` works with supabase-js: `POST /auth/v1/token?grant_type=id_token` now reads GoTrue's `id_token` field (the old `token` field still works). Before, every supabase-js ID-token sign-in failed with 400.

### Changed

- Breaking, disabled sign-ups: `allow_signup: false` now returns 422 `signup_disabled` (was 403) on `POST /auth/v1/signup`, anonymous sign-in and first-time ID-token login, with GoTrue's message `Signups not allowed for this instance`. With sign-ups allowed and `allow_anonymous: false`, anonymous sign-in returns 422 `anonymous_provider_disabled` "Anonymous sign-ins are disabled" (was 403 `signup_disabled`); with both off it returns `signup_disabled`. The browser OAuth callback redirects with `unexpected_failure` when it has a landing URL, otherwise it returns 500 `oauth_error`. Clients that checked for 403 must check the `code` or 422. `signInWithOtp` keeps its empty 200.
- Breaking, `.single()` / `Accept: application/vnd.pgrst.object+json` on `POST`, `PUT`, `PATCH` and `DELETE` now returns `406` `PGRST116` unless exactly one row is affected, for every `Prefer: return=` mode, and the transaction rolls back. It returned `200` with an array or `204` before. Use `.maybeSingle()` or drop `.single()` when a mutation may touch 0 or many rows. The `Accept` header is now parsed as a media type: parameters (`; nulls=stripped`) and `q` priorities are honoured.
- Breaking, REST and RPC row values: rows are now serialized like PostgREST (Postgres `to_json`) on list, single, CSV, insert, upsert, update, delete and RPC responses. If your client parsed the old formats, update it. See the [Value formats](docs/site/src/content/docs/build/querying.md#value-formats) table.
  - `timestamp` has no `Z` (`"2024-01-02T03:04:05"`), so JS `new Date()` reads it as local time; use `timestamptz` for instants.
  - `timestamptz` uses the database `TimeZone` with a `+HH:MM` offset, not the instancez process timezone.
  - `date` is `"2024-01-02"` (was `"2024-01-02T00:00:00Z"`).
  - A `PATCH` with `return=representation` that matches no rows returns `[]` (was `null`), and honours `Accept: application/vnd.pgrst.object+json` when exactly one row matches.
  - Float `NaN` and `Infinity` are strings (the response was an empty 200).
  - JSON object keys follow the select list (were alphabetical), and `json` columns keep their stored text. `<`, `>`, `&` and U+2028/2029 are no longer escaped in JSON bodies, as in PostgREST (RPC `count=exact` still escapes U+2028/2029).
  - Run `inz gen types` again: `interval` and `time` are now `string`.

### Documentation

- A `foreign_key` field with no `type` takes the referenced column's type; the schema page wrongly said it was always `BIGINT`.

## [0.0.11] - 2026-10-27

### Added

- Anonymous, opt-out usage and error telemetry in the `inz` CLI, sent to PostHog: `command_run` for every command, `$exception` when one fails, plus `dev_ready` and `dev_runtime_error` from `inz dev`. Unexpected `inz dev` / `inz serve` failures ask before sending a crash report with redacted `instancez.yaml` and function source. Turn it off with `inz telemetry disable`, `--no-telemetry`, `INSTANCEZ_TELEMETRY_DISABLED=1` or `DO_NOT_TRACK=1`. `inz serve` sends no usage events. See `docs/site/src/content/docs/telemetry.md`.
- `inz gen types` output now ends with `export const Constants` (empty `Enums` per schema) and adds `SetofOptions` to `rpc` functions that return `setof <table>`.
- `inz init` scaffolds a `profiles` table (`name`, `avatar_path`) FK'd to `auth.users.id`.

### Changed

- The first-run telemetry notice says it sends usage and error data, `inz telemetry status` shows how to turn it off, and the install scripts print the same notice.
- The hosted installer's `install_script` events now go to the same PostHog project as the CLI, so installs and CLI usage are reported in one place.
- Release binaries and images are built with `-trimpath`.
- Breaking, `inz gen types`: the generated file is a runtime module because of `Constants`, so it cannot be a `.d.ts`. Scalar `rpc` returns are now `T`, not `T | null`; a SQL NULL still arrives as `null`. Relationships to `auth` or other schemas are dropped; only same-schema relationships remain.

## [0.0.10] - 2026-10-25

### Added

- `inz gen types` writes `database.types.ts` from `instancez.yaml` with no database needed, for `createClient<Database>()` in `@supabase/supabase-js`. See `docs/site/src/content/docs/build/types.md`.

### Documentation

- `inz serve` needs `--allow-destructive` to apply a plan that drops a table or column.

### Fixed

- `inz dev` and `inz serve --watch` now reload when the config is saved atomically (temp file + rename, as most editors and Claude Code do). The watcher followed the file's inode and went deaf after the first rename; it now watches the parent directory, and also follows symlinked config and `.development.env` files.
- `inz dev` now also reloads functions when a file in a `functions/` subdirectory changes or any function file is deleted. `node_modules` and dot directories are ignored.
- `inz cloud deploy` no longer fails with "409 deployment already in progress". It sent function sources, secrets and `instancez.yaml` as three requests, and the first two started a deploy that blocked the third. They now go in one request, so the cloud checks the whole deploy before writing any of it and deploys once.

## [0.0.9] - 2026-10-18

### Added

- An interactive demo at `/demo/instancez-demo.html`, reached from a highlighted "Interactive Demo" button on the docs home page (key `D`), with a "Back to docs" link. It replays real `inz` sessions (`init`, `dev`, `validate`, `vet`, `serve`) and the dashboard captured from a local instance, and explains when to use each command. The `cloud deploy` chapter is illustrative. It is one self-contained file, so it embeds with an iframe (`?chrome=0`, `?chapter=`, `?autoplay=1`, and a `postMessage` API). Source, captures and embed docs live in `docs/demo/`; run `python3 docs/demo/build.py` to regenerate `docs/site/public/demo/instancez-demo.html`.

### Changed

- The hosted installer (`get.instancez.ai`) now sends its install count to PostHog instead of Umami Cloud. For each GET of `install.sh`, `install.ps1`, `/` or `/windows`, the Cloudflare Worker sends an `install_script` event with the script type (`os`), the `ref`, `utm_source` and `utm_campaign` query values, the full request URL, the `Referer` header, and the first 100 characters of your `User-Agent`. Each event uses a random id, creates no person profile, and has GeoIP lookup disabled. The scripts and `inz` send nothing. Download a binary from GitHub Releases to skip the Worker.

### Documentation

- Reserved bucket names now list `v1`, REST and RPC error statuses are documented, and the agent skill no longer shows the ignored `auth.refresh_tokens` key.

### Fixed

- A config reload now reaches the REST layer. Columns added by editing `instancez.yaml` (file watch) or saving in the dashboard were rejected by `/rest/v1/*` with `unknown column` until you restarted, and tables added that way returned 404. The table handlers now follow the engine's live config.
- The dashboard Project page crashed (`server.cors.origins is not iterable`) on a config with no `server.cors` block, such as the one `inz init` writes. `GET /_admin/config` now always returns `server.cors.origins` as an array, and the page tolerates a missing value.

## [0.0.8] - 2026-10-17

### Added

- `inz init --template <id>` scaffolds a project from a hosted template (blog, online-store, kanban-board and more), and `inz init --list-templates` lists them. It prints the secrets each template needs and which env file they go in. See `docs/templates.md`.

## [0.0.7] - 2026-10-12

### Changed

- After install, `install.sh` and `install.ps1` print a GitHub star hint: the line `gh api -X PUT /user/starred/<repo>` if `gh` is on your PATH, otherwise the repo URL. The command is only printed, never run.

## [0.0.6] - 2026-10-10

### Added

- `inz vet` lints `instancez.yaml` for security problems (open or missing RLS, hardcoded secrets, unsafe auth and CORS settings). It exits 1 at `--fail-on` severity (default `high`), and prints JSON with `--json`. Findings that one config change resolves carry an `edit` (path and value) in the JSON. The report includes a `checks` tally (`N of M checks passed`). `configvalidate.VetYAML` exposes it to Go callers and returns the findings plus that tally. The admin API serves the same report at `GET /_admin/vet`, and the dashboard shows it on a Security page with a checks-passed banner, severity filters, a finding list and detail view, and a Fix it button that rechecks the finding first, then stages its `edit` through the save confirmation. Vet severities are tuned to cut false positives on the shipped templates: policies that call an identity-aware rpc pass, read-only definer functions rank lower, and missing email verification is low without an email provider.

### Changed

- The hosted installer (`get.instancez.ai`) now counts installs. For each GET of `install.sh`, `install.ps1`, `/` or `/windows`, the Cloudflare Worker sends an event to Umami Cloud with the script type (`sh` or `ps1`), the request path and query, the `Referer` header, and the first 100 characters of your `User-Agent`. The scripts and `inz` send nothing. There is no setting to turn it off; download a binary from GitHub Releases to skip the Worker. HEAD requests are not counted.
- `inz init` next steps lead with `inz dev --embedded-pg` (no Postgres install needed) and show the own-Postgres path (`.development.env`, `INSTANCEZ_DATABASE_URL`) second.
- A `language: sql` RPC body may now start with any Postgres command (`CALL`, `SET LOCAL`, `EXPLAIN`, `DO`, and so on), as in Supabase. In 0.0.5 only `SELECT`, `WITH`, `INSERT`, `UPDATE`, `DELETE`, `VALUES`, `TABLE`, `MERGE` or an opening parenthesis were accepted. Validation now rejects a body that opens with transaction control (`BEGIN`, `COMMIT`, `END`, `ROLLBACK`, `ABORT`, `START`, `SAVEPOINT`, `RELEASE`, `PREPARE TRANSACTION`), which Postgres refuses inside every SQL function, and points at `language: plpgsql`. Block comments before the first statement may nest.

## [0.0.5] - 2026-10-06

### Added

- Sign in with Apple: `signInWithOAuth({ provider: 'apple' })` and `signInWithIdToken({ provider: 'apple' })` work once `auth.oauth.apple` is configured. `client_id` is the Services ID (comma-separate iOS bundle IDs to accept native ID tokens), and `client_secret` is a JWT you sign with your Apple `.p8` key, valid for at most 6 months. Apple's `form_post` callback is answered with a 303 to the same URL as a GET. Validation rejects a `client_secret` that is not a JWT, and an expired secret, or one that expires within 30 days, warns. See `docs/site/src/content/docs/build/auth.md`.
- `indexes[].method` (`btree` default, `hash`, `gin`, `gist`, `brin`, `spgist`); changing it rebuilds the index. For example, `gin` on a `tsvector` column enables full-text search.
- Field options `auto_updated_at: true` (timestamp fields; sets the column to `now()` on every update) and `immutable: true` (updates that change the column fail with 400, for every role including the secret key). Both run in one engine-managed `BEFORE UPDATE` trigger per table, dropped when the options are removed.
- Dashboard: table pages gain a Data tab that pages rows 20 at a time, and each bucket gets its own page with an Objects tab, a browser that pages 20 per page with cursor paging. The old browser stopped at the first 100 objects.
- `inz validate` and boot now reject a `language: sql` RPC body that does not open with a statement (`SELECT`, `WITH`, `INSERT`, `UPDATE`, `DELETE`, `VALUES`, `TABLE`, `MERGE` or an opening parenthesis), instead of failing on every call.

### Changed

- **BREAKING:** `auth.allow_anonymous` now defaults to `false`, matching Supabase. Anonymous sign-in (`signInAnonymously()`, empty-body `POST /auth/v1/signup`) returns 403 until you set `allow_anonymous: true`. `inz init` writes the flag explicitly.
- An RPC arg with `default: null` (YAML null) or the bare word `NULL` (any case) now emits `DEFAULT NULL`. Before, YAML null emitted no `DEFAULT` clause, and the string form was written as the text literal `'null'`, which failed on non-text types. For the literal text `null`, write `default: "('null')"`.
- **BREAKING:** REST and RPC database errors now use PostgREST's status mapping: not-null, check and invalid-input errors (23502, 23514, class 22) return 400 instead of 422, foreign-key and unique violations (23503, 23505) return 409, undefined column (42703) returns 400 instead of 404, and unknown SQLSTATEs return 400. `42501` (insufficient privilege) stays 403 for `anon`, a deliberate deviation from PostgREST's 401. Connection and resource errors (classes 08 and 53) return 503 (53400 returns 500), authorization errors (classes 0L, 0P, 28) return 403, `PTnnn` codes return `nnn`, and other server-side classes (for example 40 serialization failures and 55 object state) return 500. The body and SQLSTATE `code` are unchanged.
- A missing required RPC argument now returns 404 `PGRST202` with a hint naming the argument (was 400), as in PostgREST.
- **BREAKING:** the `/api` prefix and the `/api/_admin` and `/api/storage/...` mounts were removed; use `/_admin` and `/storage/...`.
- **BREAKING:** generated absolute URLs (OAuth `redirect_uri`, email verify, magic and recovery links such as `<base>/auth/v1/verify`) no longer carry a prefix. OAuth providers must register `<base>/auth/v1/callback/<provider>`, and links in already-sent emails stop working.
- `v1` is now a reserved storage bucket name.
- `inz dev` defaults to local storage (`type: local`, `path: ./uploads`) when the config declares buckets but no `providers.storage`. `inz validate` and `inz serve` still require a provider.
- `inz serve` logs config warnings at startup and on every reload, as `inz validate` and `inz dev` already did.
- The OAuth callback redirects to your `redirectTo` (or the first `auth.redirect_urls` entry) with GoTrue-style `error` parameters when the provider reports an error or returns no email. With no redirect target it returns a JSON error. A missing email used to return a bare 400, and a provider `error` fell through to 400 `Missing authorization code`.
- The role behind the dashboard SQL editor's `run_sql` can now `SELECT` from `auth.users` (every column except `password_hash`) and from `storage.objects`. It still has no write access to the `auth` and `storage` schemas. The grants are re-applied on every boot.
- The dashboard table page no longer shows the Migration Preview section.
- Code functions' HTTP client no longer follows redirects; the response is returned to your code.
- `storage.objects.uploaded_by` is now `ON DELETE SET NULL`, so deleting a user who uploaded files no longer fails. Existing databases are healed on boot.
- Migrations no longer check RPC function bodies (`check_function_bodies` is off), so a SQL body can reference a table created later in the config.

### Fixed

- OAuth login without PKCE no longer fails with `Invalid OAuth state` when the API is reached on a different host than the provider callback (for example `<app>.instancez.app` vs a custom domain). The state now lives in the database, like PKCE and identity linking, and the `oauth_state`/`oauth_redirect_to` cookies are gone. Like Supabase, plain flows are not bound to the browser that started them; use `flowType: 'pkce'` for that. Each new login deletes up to 100 `auth.flow_state` rows older than 24 hours. A login in flight during the upgrade fails once; users retry.
- `foreign_key.on_delete` accepts `set null` and `set-null` (any case, surrounding spaces) as `set_null`.
- `inz dev --embedded-pg` serializes startup across concurrent processes with a per-user file lock (5-minute timeout).

## [0.0.4] - 2026-09-29

### Added

- Per-table `rls_enabled` in `instancez.yaml`. `true` enables and forces RLS even with no policies (deny-all for `anon`/`authenticated`), and with `true` set, removing the last policy no longer turns RLS off. `false` disables RLS and is rejected when the table declares policies. Leaving it unset keeps the old behavior (on only if the table has policies, off the moment the last policy is removed), so existing projects migrate with no DDL change. `inz init`, the examples, and the dashboard's new-table flow now write it explicitly, defaulting to `true`.
- `inz validate` and `inz dev` print non-blocking warnings: a table without `rls_enabled`, a table with RLS disabled, and `server.max_limit: 100` (the old default).
- Composite primary keys: mark two or more fields `primary_key: true`. The REST API and supabase-js upserts (`onConflict: 'a,b'`) work on them.
- `rpc.<name>.set:` pins per-function settings on `CREATE FUNCTION`: `search_path` (comma-separated lowercase schema names or `"$user"`, or `""` for an empty path; a bare `search_path:` means `""`), `statement_timeout`, `lock_timeout` and `work_mem`. Values outside Postgres's ranges (`work_mem` 64kB to 2147483647kB, timeouts up to 2147483647ms) fail validation. Pair it with `security: definer`, which now warns (`inz validate`, `inz dev`) when `search_path` isn't set. Changing or removing `set:` is applied on the next migration.
- Storage: `HEAD /storage/v1/object/public/<bucket>/<path>`, `GET /storage/v1/object/info/public/<bucket>/<path>`, and `/storage/v1/render/image/{public,authenticated,sign}/<bucket>/<path>`. supabase-js `getPublicUrl`, `download` and `createSignedUrl` with a `transform` option now work. A signed transform URL carries its transform in the token, and query parameters can't change it.
- Storage: `upload({ metadata })` stores user metadata, returned by `info()`, as in Supabase.
- Aggregates next to embeds on setof RPC results (`rpc/fn?select=status,count(),messages(id)`) group by the embed, as on tables. `count=exact` still counts ungrouped rows and now applies `!inner` to-one embeds.
- Many-to-many embeds through a junction table whose primary key includes a FK to each side (`posts?select=*,tags(*)` through `post_tags`), as in PostgREST. Filters, order, limit, offset and `!inner` work as on has-many embeds, on tables and setof RPCs. FK hints also accept the referenced column and the constraint name (`<table>_<column>_fkey`).

### Changed

- Requests running as `anon` or `authenticated` can no longer read or write `auth.*` tables, which matches Supabase. RLS policies or `security: invoker` RPCs that query `auth.users` directly now get `permission denied`; move that data into your own table or use a `security: definer` RPC. `auth.uid()`, `auth.role()`, `auth.email()`, `auth.jwt()` and foreign keys to `auth.users.id` are unaffected.
- Startup now re-applies database privilege fixes on every boot, including `inz serve` without `--migrate`, and boot fails if the privilege fix fails.
- **Breaking:** session JWTs now carry Supabase's top-level `aal` and `amr` (`[{method, timestamp}]`) claims, with a `session_id` that stays the same across refreshes. `aal` is no longer written into `app_metadata`; RLS policies reading `auth.jwt()->'app_metadata'->>'aal'` must switch to `auth.jwt()->>'aal'`.
- `GET /auth/v1/user` and session responses now include `user.factors`, so supabase-js `mfa.listFactors()` and `mfa.getAuthenticatorAssuranceLevel()` work.
- **Breaking:** REST reads no longer stop at 20 rows when no `limit` is given, matching PostgREST. `server.max_limit` (new default 1000, `-1` to disable) now caps table reads, setof RPCs and top-level has-many embeds, the way PostgREST's `db-max-rows` does. Clients that relied on the 20-row default now get up to 1000 rows; see Upgrading if your YAML has `max_limit: 100`.
- Storage: a legacy `/api/storage` `GET` on a public bucket with a present but invalid `Authorization: Bearer` token now returns 401 instead of falling back to anonymous access.
- Storage: `createSignedUrls` with an empty path list or more than 1000 paths now returns 400.
- Storage: `/storage/v1/object/info/authenticated/<bucket>` with no path now returns 400 (was 404).
- **Breaking:** a filter on a non-`!inner` embed (`users.username=eq.x`) no longer drops parent rows. Like PostgREST, it only filters the embed: an unmatched to-one embed is `null`, a to-many embed is `[]`, and `count` follows. Use `!inner` to filter the parents.
- **Breaking:** the JSON query plan (`Accept: application/vnd.pgrst.plan+json`) is now returned bare, as in PostgREST: `[{"Plan": ...}]`, not `[{"QUERY PLAN": [{"Plan": ...}]}]`. See Upgrading.
- **Breaking:** `POST /storage/v1/object/sign/...` now returns a relative `signedURL` (`/object/sign/<bucket>/<path>?token=...`), as Supabase does, instead of an absolute S3 or `file://` URL. It is redeemed at `GET /storage/v1/object/sign/...` with no apikey: on S3 that 302s to a presigned URL valid for at most 60 seconds, and on the local provider instancez streams the object. Rotating the JWT signing key invalidates every outstanding signed download URL. See Upgrading.
- **Breaking:** a `public: true` bucket no longer gets an implicit `select` policy, which matches Supabase. `public` now only means anyone can download through `/storage/v1/object/public/<bucket>/<path>` (and the legacy `GET /api/storage/<bucket>/<id>`), which looks the one object up without RLS. Listing, `exists`, `info`, signing, `update`, `move` and `delete` follow the bucket's `rls:` policies only. Existing `<bucket>_public_select` policies are dropped on the next boot. See Upgrading.
- Storage: `GET /storage/v1/object/public/<bucket>/...` on a private bucket now returns the same 404 `Bucket not found` as a missing bucket (was 400 `not_public`), as in Supabase, so private bucket names can't be discovered.
- **Breaking:** `Prefer: count=exact` on an aggregate query (table or RPC, e.g. `select=status,count()`) now counts the rows matching the filters and ignores `GROUP BY` and `having`, as PostgREST does. Table aggregates used to count the groups. See Upgrading.
- **Breaking:** bucket names `public`, `sign`, `authenticated`, `info`, `upload`, `list`, `move` and `copy` now fail validation. The storage router reads them as `/storage/v1/object/<segment>` routes, so a bucket with one of those names couldn't be reached (a bucket named `sign`, for example, couldn't be read with `.download()`). See Upgrading.
- `GET /rest/v1/<table>` with a comma-separated `Accept` now picks the media type PostgREST would: highest `q` first, then the entry with more parameters, then list order. `application/vnd.pgrst.plan+json, application/json` now returns the plan (406 without the secret key) instead of ignoring it.
- **Breaking:** reads and setof RPCs with `Prefer: count=…` now return PostgREST's status: 206 when the page holds fewer rows than the total, 416 `PGRST103` (`Content-Range: */N`) when the offset is past the total, 200 otherwise. A `Range` header without a count now returns 200 instead of 206, and `Range` is ignored on HEAD, as in PostgREST. supabase-js reports a page past the end as an error with `data: null` and `count: null`. See Upgrading.
- **Breaking:** `limit`, `offset` and `Range` follow PostgREST on every request. A negative `limit` or an empty range (`.range(5, 4)`, `limit=0&offset=5`) returns 416 `PGRST103` with or without a count (a negative `limit` used to be 400). A negative `offset` is ignored. A malformed `Range` header is ignored instead of returning 400, the `items=` prefix is no longer accepted, `3-` is open-ended, and `9-0` returns 416. The header is intersected with `limit`/`offset`. Inserts, updates, deletes and RPCs run the same check before touching a row, and `PUT` with `limit` or `offset` returns 400 `PGRST114`.
- **Breaking:** storage requests with only the publishable key now run as `anon` under the bucket's `rls:` policies on list, list-v2, info, exists, sign (single and batch), download, upload, update, `createSignedUploadUrl`, remove, move and copy, as in Supabase. A bucket without `rls:` still gives `anon` nothing: `list()` returns `[]` instead of 401, reads return 404, writes return 403, and move or copy touching it return 404. `emptyBucket` and the bucket routes still require a user JWT. See Upgrading.
- An `Accept` entry `application/vnd.pgrst.plan; for="<unsupported>"` is now skipped when a later entry can be served, as in PostgREST; with nothing else servable it is still 406 `PGRST107`. `application/*` stays unmatched, as in PostgREST.
- **Breaking:** storage `info()` (`/object/info/...`) returns Supabase's shape: `metadata` is the object's user metadata (`{}` for new uploads, `null` for older rows) instead of instancez's storage metadata, `created_at`/`updated_at` are ISO 8601 (`2026-01-02T03:04:05.000Z`), and the body adds `last_modified`, `bucket_id`, `etag` and `cache_control`.
- **Breaking:** storage uploads, upserts, updates and signed uploads replace the object's user metadata on every write; a write without `metadata` stores `{}`, as in Supabase. Malformed metadata returns 400 `invalid_metadata`, and more than 1 MiB returns 413.
- **Breaking:** storage `list()` items use the object UUID as `id` (was the key), ISO 8601 timestamps and a new `last_accessed_at`. Nested keys fold into one folder entry each (`id`, `metadata` and timestamps `null`) instead of a flat list. `search` is a case-insensitive prefix match under the folder (was a substring), prefix matching is case-insensitive, `%` and `_` are literal, `sortBy` is honored, and `limit` caps at 1500.
- **Breaking:** storage `list-v2` returns `hasNext`, `nextCursor` and `nextCursorKey` instead of `has_next` and `next_cursor`, so supabase-js `listV2()` paging works. `nextCursor` is opaque: an object name no longer works as `cursor`, and a malformed cursor returns 400. Names are full keys, folders end with `/` and look like `{id: null, name, bucket_id, updated_at, created_at, last_accessed_at}`, objects gain `key` with `with_delimiter`, ordering is byte-wise, and `limit` defaults to and caps at 1000.
- **Breaking:** an embed that matches more than one relationship (two FKs to the same table, two junctions, or a FK and a junction) returns HTTP 300 `PGRST201` with the candidates in `details` and the hints that resolve it, as in PostgREST. It used to pick the first FK silently.
- **Breaking:** a FK written with a schema for a table outside `instancez.yaml` (`auth.users.id`) can't be embedded, and a two-part reference (`notes.id`) always means `public.notes`, matching the migrator. Before, the first failed at SQL time and the second could embed a same-named table in another schema.
- **Breaking:** `Accept: application/geo+json` on a table without a geometry column returns PostgREST's errors instead of 406 `PGRST118` (PostgREST's `PGRST118` is an unrelated order error): 404 `42883` when PostGIS isn't installed, and 400 `22023` `geometry column is missing` when it is and rows came back.

### Fixed

- An upsert whose payload has only key columns (a junction row, `.upsert({post_id, tag_id}).select()`) now returns the row instead of `[]`. `resolution=ignore-duplicates` still returns nothing for existing rows. Like PostgREST, this is a real UPDATE: UPDATE triggers fire, it needs UPDATE privilege and an UPDATE policy, and a batch with a duplicate key errors.
- Storage: a NUL byte in a list `prefix`, `search` or `cursor` now returns 400 instead of 500.
- While a destructive migration is blocked, storage policies that call an RPC the migration hasn't created yet are set to `false` (deny all) until the migration applies.
- Storage `list()` keeps objects whose names differ only by case (`a.txt` and `A.txt`); the skip-scan used to return only one of them. It also stays index-bounded when the caller runs under RLS, where the `lower(name)` filter used to force a scan of the whole prefix.
- Storage `listV2()` with `sortBy` `created_at` or `updated_at` now sorts by time without `with_delimiter`, as in Supabase.
- Storage plain signed download URLs streamed by the local provider now send `Expires` at the token expiry instead of a one hour `Cache-Control`.
- Storage `GET` and `HEAD` routes now return 400 `invalid_key` for a bad key before the access check, so a guest no longer sees 404 for it.
- supabase-js `.explain()` now returns the query plan for the secret key. The `for` and `options` Accept parameters are honored, media types match case-insensitively, and plan transactions are always rolled back. `options=wal` without `analyze` returns 400 `22023` instead of 500.
- `.explain()` on insert, upsert, update, delete and rpc now returns 406 `PGRST107` before auth or any SQL runs, even when the Accept list also offers another type. Before, a secret-key `.delete().explain()` ran the delete and returned rows.
- supabase-js `linkIdentity()` works: `/user/identities/authorize` now accepts GET, which supabase-js sends, as well as POST.
- supabase-js `error.code` now returns the auth error code (`user_banned`, `insufficient_aal`, …). `/auth/v1` error bodies carry GoTrue's `error_code` field next to `code`; REST errors are unchanged.
- `verifyOtp({ type: 'magiclink' })` now marks the email confirmed, as GoTrue does, so magic-link users can later link a Google login by email.
- `count=exact` / `planned` / `estimated` now count what the query actually returns. They include `!inner` embeds and `!inner` embed filters, work on non-public schemas, run in the same transaction as the rows, and return an error instead of silently dropping the count.
- Upgrading instancez with an unchanged `instancez.yaml` now adds new `auth.*` columns and indexes at boot. Before, they only reached a database when the config changed. This also adds the missing `attempts` column to `auth.one_time_tokens` on databases that enabled email auth after first boot.
- A code function stuck in a CPU-bound loop no longer permanently takes out a worker. After a timeout the worker is health-checked and replaced if unresponsive. Function responses over 6 MB now return 502 instead of being buffered without limit.
- Reloading functions (dev hot reload, `serve --watch` bundle change) no longer kills calls in flight. The old runtime drains for up to 30s before its workers stop.
- Storage: batch signed URLs, copy, move, remove, `emptyBucket` and the legacy `/api/storage` routes now respect `storage.objects` RLS. Previously some of them signed, copied or deleted objects the caller couldn't read or delete.
- Storage: object keys with `..` segments are rejected, and the local provider can no longer write outside its directory.
- An aggregate next to an embed (`select=count(),users(username)`, `select=amount.sum(),...customers(name)`) returned 500. The embed is now a group key, as in PostgREST, for belongs-to, has-many, and spread embeds.
- An aggregate next to an embed on an RPC result (`rpc/fn?select=count(),messages(id)`) returned 500; it now groups by the embed.
- Aggregates with plain columns on setof RPC results (`rpc/fn?select=status,count()`) now group by those columns instead of returning 500.
- `select=*` with an aggregate (`select=*,count()`) returns 400 on tables and RPCs. Before, it returned 500 on tables and dropped the aggregate on RPCs.
- A Postgres grouping error (`42803`) now returns 400 instead of 500.
- An empty page now sends `Content-Range: */*` (or `*/N` with a count) on tables and RPCs, as PostgREST does, instead of `0-0/*` or `0-0/N`. An `offset` past the end sends `*/N` instead of `10-10/N`.
- A filter on a spread embed (`select=id,...users(username)&users.status=eq.x`) keeps every parent row; unmatched spread columns are `null`.
- Storage: downloading an object whose row exists but whose file is gone from the local provider (including a path under a file) now returns 404 `not_found` instead of 500.
- Storage: downloads send `nosniff`, and HTML/SVG/XML/JS are served as attachments.
- Storage: image transforms are capped at 2500px, 25MB and 50MP. Signed URL expiry is capped at 7 days. Uploads no longer hold a database connection while the body streams. Multipart and signed uploads record real sizes, and signed uploads enforce the bucket's MIME allowlist. S3 copies of keys with special characters work.
- Storage: `createSignedUploadUrl`'s response `url` now includes `?token=`, so `@supabase/supabase-js`'s `uploadToSignedUrl()` and `createSignedUploadUrl()` work end-to-end (storage-js reads the token from the URL).
- Storage: `bucket.info()` now works, served at `/storage/v1/object/info/<bucket>/<path>`.
- Storage: an upload commit failure no longer deletes the object's bytes; on update/upsert the row already pointed at the key that was just overwritten, so the old delete destroyed live data whether or not the commit actually failed.
- A column-list to-one embed (`author(name)`) with no matching row is now `null` instead of `{"name": null}`.
- Storage: a restrictive RLS policy on one bucket no longer denies every other bucket. `storage.objects` is shared across buckets, so a restrictive policy scoped with `bucket_id = X AND (...)` ANDs against every other bucket's rows too; it's now scoped with `bucket_id <> X OR (...)` so the restriction applies only to its own bucket. Existing databases get the fixed policy on the next boot, without a config change.
- Storage: signed-URL redirects and the legacy `GET /api/storage/<bucket>/<id>` download route request S3 response overrides for `Content-Type`, `Content-Disposition` (attachment for active content) and `Cache-Control`.
- supabase-js `createSignedUrl` and `createSignedUrls` now return URLs that work. Before, storage-js glued the absolute S3 URL onto the API URL, which broke them. The `download` option (`true` or a filename) now sets `Content-Disposition`, safely encoded.
- Storage: `?download=` on public and authenticated downloads now sets `Content-Disposition`, so `getPublicUrl(path, { download })` and `download=` links work.
- A setof RPC with `Prefer: count=exact` runs the function once instead of twice, so VOLATILE functions no longer apply their side effects twice. `count=planned` and `count=estimated` on RPCs now return an estimate instead of `*`.
- A table with more than one `primary_key: true` field no longer fails to deploy with "multiple primary keys". A migration that would change which columns form a live table's primary key now fails with a clear error (422 from the config API) instead of silently leaving the old key, unless the live table already has the new key. A default upsert now targets the key Postgres actually has. `inz validate` warns about an FK to one column of a composite key without a unique index on it, even when the column has `unique: true`, which adds no constraint to an existing column.
- Migrations now create RPCs before RLS policies, so a policy that calls a user RPC deploys on a fresh or existing database. Dropping or re-signing an RPC first drops the instancez-managed policies that call it (and recreates them), without `CASCADE`. A policy instancez doesn't manage that still calls it stops the migration with `rpc <name> is still used by policy <policy> on <schema>.<table>`.
- `!inner` on a has-many embed of a setof RPC result now drops parents that have no children, as in PostgREST, and the count matches. RPC embed aliases (`m:messages(id)`) now name the key in the result.
- The legacy `/api/storage` routes with an anon-role JWT on a bucket without `rls:` now return 403 on sign and 404 on private download and delete.
- A default upsert whose live primary key lookup fails now returns that database error instead of 25P02 `current transaction is aborted`.
- A unique index on one column of a composite key is now created before a new foreign key that references it, on a fresh deploy and when both arrive in the same change. Before, the deploy failed with `there is no unique constraint matching given keys`. A foreign key to one column of the table's own composite key is added after that index too, as `<table>_<column>_fkey`.
- A query behind a transaction-pooling proxy (PgBouncer, RDS Proxy, the Supabase pooler) could intermittently fail with `SQLSTATE 08P01` ("bind message has N result formats but query has M columns"), most visibly as a boot-time `harden ... get_last_migration` error. The pooler could hand a query's Bind a different backend connection than its Describe, binding against that backend's unrelated statement. Every owner-pool query now runs inside an explicit transaction, which pins the connection to one backend for the whole exchange.

### Security

- RPC and REST select/filter/order identifiers and embed columns/aliases are now strictly validated, so unsafe or undeclared identifiers return 400, and enum/pattern CHECK literals are escaped.
- Every auth service query (signup, sign-in, tokens, password/email flows, MFA, admin) now runs as `service_role` regardless of the caller's session, and fails closed if the role can't be set instead of running unpinned.
- `anon` and `authenticated` could read **and modify** every `auth.*` table. That covered password hashes, refresh tokens, TOTP secrets and the JWT signing private keys in `auth.jwt_keys`. The worst case: a client holding only the publishable key could insert its own signing key into `auth.jwt_keys` and mint accepted tokens for any user, or overwrite `password_hash`. They could also read `_instancez_migrations`, which stores the resolved config including OAuth client secrets, S3 keys, the Resend API key and function env values. `auth.jwt_keys` is now revoked from all three API roles (`anon`, `authenticated`, `service_role`); `_instancez_migrations` is revoked from those three plus the seed role used by `run_sql`, if one is configured. Existing databases are fixed on the next boot, without a config change, provided the migration (owner) login owns the `auth` tables — Postgres only warns, and does not error, when a non-owner role runs `REVOKE`, so a misconfigured owner DSN silently leaves the old grants in place.
- A retired JWT signing key stops verifying once `jwt_expiry` has passed since its retirement. Before this change it verified forever.
- A transient database error while loading the signing key no longer mints a replacement key, which used to sign every user out.
- OAuth and Google ID-token logins no longer take over accounts by email. A returning login matches on the provider user ID first. A new login links by email only when the provider marks the email verified (Google `verified_email`/`email_verified`, GitHub's verified email list instead of the public profile email), and never to an unverified account that has a password, a session or another identity. That case now returns 422 `email_exists`; an unverified provider email returns 422 `provider_email_needs_verification`. OAuth sign-up now honors `allow_signup: false` (403 `signup_disabled`). The admin-update duplicate-email 422 now carries code `email_exists` instead of `PGRST000`.
- MFA `verify` now requires a `challenge_id` and spends the challenge's attempt atomically (closing a check-then-act race on the 5-attempt cap), and rejects a TOTP code whose 30-second step was already used on that factor, which GoTrue does not. Once a factor is verified, enrolling another factor or unenrolling that factor now needs an `aal2` session (403/422 `insufficient_aal`), closing an aal1-to-aal2 self-elevation path. Verifying a factor for the first time signs out the user's other aal1 sessions; a step-up verify of an already-verified factor only revokes the current session's aal1 row.
- MFA challenge creation is now capped at 10 per factor per 5-minute window (429 `over_request_rate_limit`), closing a TOTP brute-force path where an aal1 session could cycle unlimited challenges instead of reusing one under `maxMFAAttempts`. Unenrolling a factor is now also conditional in SQL on its verified status, closing a race where an aal1 session could delete a factor the instant it was promoted to verified.
- `linkIdentity` is now bound to the browser that started it. Before, anyone could send a signed-in user's link URL to a victim; finishing it attached the victim's provider identity to the sender's account, and since logins now match on provider identity first, the victim's next OAuth login landed in the sender's account. `/user/identities/authorize` now sets an HttpOnly, SameSite=Lax `oauth_link_state` cookie (over HTTPS it's Secure and named `__Host-oauth_link_state`, so a sibling subdomain can't overwrite it), and the callback refuses the link without a matching cookie (400 `bad_oauth_state` when there's no redirect target). The link state is now single use under concurrency. The cookie only reaches the browser when the frontend calls the API on the same origin, so a cross-origin frontend can't complete `linkIdentity` (a documented limitation, not a bug). An anonymous account is now never linked to an OAuth login by email.
- Email OTP hardening. Concurrent wrong guesses can no longer exceed the 5-attempt cap on a 6-digit code, and a code or link now works exactly once under concurrency (before, parallel requests could each consume it). `/otp`, `/resend` and `/recover` now send at most one email per user and purpose every 60 seconds; `admin.generateLink` starts that same cooldown. `/resend` answers a repeat with 429 `over_email_send_rate_limit`, matching GoTrue; this is the one exception to the enumeration protection below, since a 429 confirms the account exists. `/otp` and `/recover` answer with the same empty 200 as an unknown address instead, so those two don't reveal anything. `/otp` no longer creates users when `allow_signup` is `false`. A code burned by wrong guesses stays blocked, link included, and still counts toward the cooldown. `/verify` with `type: magiclink` now accepts only signup and magic-link tokens, so a recovery or email-change token can't be used to sign in. `/resend` sends nothing for `signup` when the address is already confirmed, or for `email_change`, since email changes apply immediately and none is ever pending. Both cases return an empty 200.
- **Breaking:** `signUp` under `email.verify_email: true` no longer hands out a session for the unconfirmed account; it now returns the user with no session, matching Supabase. `updateUser({ password })` now signs out the account's other sessions, keeping only the caller's.
- Refresh-token reuse is now detected: replaying an already-rotated token revokes its whole session family. A 10-second grace window returns the session's live token instead, so two tabs refreshing at the same moment don't knock each other out.
- `banned_until` is now enforced on every sign-in and refresh path (403 `user_banned`). GoTrue returns 400 on the password grant specifically; instancez returns 403 everywhere, a deliberate deviation for one uniform status. The dashboard's "disable user" action now bans the user instead of only revoking their tokens.
- JWT verification now pins `RS256`/`HS256` (`jwt.WithValidMethods`), and `/auth/v1/token/verify` shares the same verifier as the request middleware instead of its own unpinned parse. `oauth_state`/`oauth_redirect_to` cookies are now `Secure` and `SameSite=Lax` over HTTPS, with a `__Host-` prefix, matching `oauth_link_state`.
- Query plans (`Accept: application/vnd.pgrst.plan+json|text`) are only returned to the secret key. Anon and user tokens could read execution plans before, which exposed table sizes and index layout.
- `server.timeouts.db_query` (default 10s) is now a Postgres `statement_timeout` on every API transaction, not just list reads. It holds for anon, authenticated and service_role, so one slow RPC or filter can no longer pin a pool connection.
- `server.timeouts.request` (default 25s) now bounds how long `/rest/v1` and `/auth/v1` requests may take to read or write, which stops slow-body and slow-reader clients from holding connections open. Storage and functions are exempt.
- `/metrics` labels now use route templates (`/rest/v1/rpc/:name`), with `unmatched` for unknown paths and `OTHER` for non-standard methods. Before, every distinct URL added a series that was never freed. The mislabelled `quantile="0.5"` (it was a mean) is gone, and `_count`/`_sum` are now true cumulative totals.
- A table with `rls_enabled: true` and no policies is deny-all for `anon`/`authenticated` (reads return zero rows, writes fail), rather than having RLS left off. Removing a table's last policy while `rls_enabled: true` stays set no longer opens the table back up. The dashboard's new-table default is `rls_enabled: true`, so new tables start deny-all until you add policies.
- Storage uploads now check the caller's RLS policy before spooling the request body to disk, so an RLS-denied or anonymous caller can no longer force up to `max_size` bytes of disk I/O per request.
- Storage downloads through an authenticated route (not the `public/` route) on a public bucket now get `Cache-Control: private`, not `public`, since RLS on that route can still be per-caller.
- Storage downloads with a `multipart/*` content type (e.g. `multipart/x-mixed-replace`) now download as an attachment instead of rendering inline.

### Upgrading

- Keep the mixed-version window short. The first upgraded instance revokes anon's access to `auth.*`. From then on, older instances run their refresh-token, signup-confirmation, and one-time-token (resend) writes as `anon` and lose access, so sign-in, refresh, and signup confirmation/resend routed to them fail until the rollout finishes.
- Rolling back to an older release needs a manual step: re-grant the old privileges yourself. An older binary with an unchanged config never re-runs the grants.
- Check `server.max_limit` in your `instancez.yaml`. Dashboard saves from older releases wrote the old default, `max_limit: 100`, which was never enforced. It is now a hard cap, so every read, `.range()` included, silently stops at 100 rows (only `Content-Range` shows it). Remove the line to get the 1000 default, or set the cap you want. `inz validate` and `inz dev` warn about this value.
- `aal` moved out of `app_metadata` into a top-level JWT claim. Before rolling out, update any RLS policy or client code that reads `auth.jwt()->'app_metadata'->>'aal'` or `user.app_metadata.aal` to `auth.jwt()->>'aal'` and the top-level `aal` claim instead.
- Sessions that were aal2 before the upgrade come back as `aal1` on their first refresh, because existing refresh tokens get the new `aal` column with default `aal1`. MFA-gated RLS denies them until the user verifies a factor again.
- With `email.verify_email: true`, `signUp` now returns the user with `session: null`. Frontends that signed users straight in must show a "check your email" step and sign in after confirmation.
- Over HTTPS, an OAuth login that starts on one version and finishes on the other fails (during a rolling deploy, or across the upgrade). The state cookie is now `__Host-oauth_state`, so the callback can't find the cookie it expects. Users just retry the login.
- A filter on a non-`!inner` embed no longer hides parents that don't match: their embed is `null` (to-one) or `[]` (to-many), and `count` includes them. Add `!inner` to keep filtering parents.
- Code that reads JSON plans from raw HTTP must drop the `QUERY PLAN` wrapper: read `body[0].Plan` instead of `body[0]["QUERY PLAN"][0].Plan`. supabase-js `.explain({ format: 'json' })` needed no wrapper and now just works.
- Raw HTTP clients of `POST /storage/v1/object/sign/...` must prefix the returned `signedURL` with `<api url>/storage/v1`, the same as for Supabase. supabase-js does this already. Signed download URLs minted before the upgrade are absolute presigned S3 URLs and keep working until they expire. Rotating the JWT signing key now invalidates signed download URLs, as it already did for signed upload tokens. Anyone holding one gets 400 `invalid_token` and must request a new URL.
- During a rolling deploy, a signed download URL minted on an upgraded instance fails if an older instance redeems it (the old router reads `sign` as a bucket name and asks for an apikey). Keep the window short.
- Rename any bucket called `public`, `sign`, `authenticated`, `info`, `upload`, `list`, `move` or `copy` before upgrading, or the config fails validation and boot stops. A rename is a new bucket: copy the objects across and move the policies with it.
- Clients that read the total from `Content-Range` on an aggregate query with `count=exact` now get the number of matching rows, not the number of groups. Count the returned rows instead if you need the group count.
- Public buckets no longer let anon or other users list or select object rows. If you relied on that, add an explicit `select` policy to the bucket (`- operations: [select]` with `using: "true"` restores the old behavior). A public bucket that declares `update` or `delete` also needs a `select` policy, since Postgres must see a row before it can update or delete it. A public bucket in a project where no bucket declares `rls:` is unaffected, since `storage.objects` RLS is off there.
- The first upgraded boot drops `<bucket>_public_select` for every configured bucket, public or not. instancez owns that name, so a policy you wrote by hand under that name is dropped too; rename it first. The drop takes a brief lock on `storage.objects`, bounded by the migration `lock_timeout`; later boots see no such policy and take no lock.
- Clients that page with `count` and treat any non-200 as an error must accept 206. A page past the end now comes back as 416 `PGRST103` (supabase-js: `error.code === 'PGRST103'`, `data === null`, `count === null`; on `head: true`, `error.message` is `''`) instead of `[]`; stop paging when `offset >= count`. Uncounted `.range(n, n - 1)` and `.limit(-1)` are also 416 now.
- Guest storage calls that used to get 401 now run as `anon`. Review each bucket's `rls:` policies: a `select`/`insert` policy that doesn't check `auth.uid()` (for example `using: "true"`) now opens that bucket to publishable-key callers, as in Supabase. Guest writes to a bucket without `rls:` return 403 instead of 401.
- Code that reads storage `list()`, `listV2()` or `info()` must move to the Supabase shapes above: `hasNext`/`nextCursor` on list-v2, the UUID `id` and folder entries on `list()`, and `info().metadata` holding user metadata. Pass the returned `nextCursor` back as `cursor` instead of an object name.
- The first boot after upgrading adds a generated `name_lower` column to `storage.objects` and two indexes (`bucket_id, name COLLATE "C"` and `bucket_id, name_lower, name COLLATE "C"`). Each step runs on its own with an 8s `statement_timeout`, so boot waits at most about 21s. The column rewrite holds an exclusive lock, so reads and writes both wait for it; an index build blocks writes. Boot skips both, with a warning, when `pg_relation_size('storage.objects')` is over 128 MB; that size is read only when a step is missing, under the same lock budget, and a lock timeout there skips the heal with a warning. Tables under 128 MB can still time out on slow disks, so run the SQL below when the warning appears. A concurrent first boot may wait for another instance's heal (bounded by the heal timeout). Neither a timeout, a skip nor a lock failure stops boot, and boots retry (a skipped large table is retried and skipped every time). An `INVALID` index left by a failed manual build counts as missing. Until the column exists, `list()` uses a slower query. It seeks the index on the first letters of the prefix (up to 256 case variants) and reads every object under those letters, so a long prefix stays cheap but an empty or very short one on a big bucket is slow. On a large table, run this yourself in a quiet window (the index builds do not block writes; drop an `INVALID` index first):
  ```sql
  ALTER TABLE storage.objects ADD COLUMN name_lower TEXT COLLATE "C" GENERATED ALWAYS AS (lower(name)) STORED;
  CREATE INDEX CONCURRENTLY IF NOT EXISTS objects_bucket_name_c_idx ON storage.objects (bucket_id, name COLLATE "C");
  CREATE INDEX CONCURRENTLY IF NOT EXISTS objects_bucket_name_lower_c_idx ON storage.objects (bucket_id, name_lower, (name COLLATE "C"));
  ```
  A database that already has the column and indexes takes no lock.
- Embeds that now return 300 `PGRST201` need a hint: `users!created_by(*)`, `users!tasks_created_by_fkey(*)`, or `tags!post_tags(*)` for a junction. The error's `hint` lists the options.
- Storage writes now replace user metadata: send `metadata` on every upload, upsert and update that should keep it, since a write without it stores `{}`.
- Embeds through a FK to a table outside `instancez.yaml` (`auth.users.id`) no longer resolve. Embed a public table that holds that data (such as `profiles`) or declare the table in the config. A two-part reference (`notes.id`) now means `public.notes`.
- GeoJSON clients that matched 406 `PGRST118` must handle 404 `42883` (no PostGIS) and 400 `22023` (no geometry column).
- Raw HTTP clients that relied on 400 for a malformed `Range` header now get it ignored, and `PUT` with `limit` or `offset` returns 400 `PGRST114`.
- Adding or removing `primary_key: true` on a live column used to change nothing; it now fails the migration (422 `primary_key_change` from the config API). Revert the flag, or drop the column and add a new key column in one change with `--allow-destructive`.
- `security: definer` RPCs without `set: { search_path: ... }` now print a warning on `inz validate` and `inz dev`. It doesn't block boot.

## [0.0.3]

### Added

- Traces and logs now export over OTLP, driven by the standard `OTEL_*` environment variables. Export stays off unless `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_TRACES_EXPORTER`, or `OTEL_LOGS_EXPORTER` is set, so deployments that set none of them are unaffected. Spans cover HTTP requests, Postgres queries, code function calls, Resend, and S3, and request logs carry `trace_id` and `span_id`. Stdout logging keeps working either way. Code inside the Node worker and metrics aren't covered yet. See the Observability page in the docs.

### Security

- Bumped `go.opentelemetry.io/otel` to 1.43.0, the OpenTelemetry log modules to 0.19.0, and `golang.org/x/crypto` to 0.52.0, clearing ten advisories: CVE-2026-39882 and CVE-2026-39883 in OpenTelemetry, and eight ssh ones in `x/crypto`.

## [0.0.2]

### Changed

- Migrations now block renames that would silently drop data. A rename that isn't declared in `instancez.yaml` is treated as a drop-and-recreate and gated behind an explicit destructive-change confirmation instead of quietly discarding the column or table.

### Fixed

- REST writes now return 422 instead of 500 when a nested object is sent for a scalar column (e.g. `{"col":{"not":false}}`), with the PostgREST error envelope.

## [0.0.1]

First tagged release.

### Added

- Auth: password, magic link, email OTP, anonymous sign-in, OAuth (Google, GitHub), and TOTP MFA, wire-compatible with `@supabase/supabase-js`
- PostgREST-style REST API (`/rest/v1`): filters, embeds, upsert, CSV export
- SQL functions (RPC) at `/rest/v1/rpc/:name`
- JavaScript code functions (Node.js workers) at `/functions/v1/:name`
- Storage: local or S3-backed buckets, RLS on objects, signed URLs, image transforms
- Row-level security as the authorization layer, enforced through a two-login Postgres role model
- YAML-driven schema: `instancez.yaml` diffed against the live database and migrated on boot
- Dashboard (`@instancez/console`): manage tables, auth, storage, functions, RPC, and providers
- CLI: `init`, `dev`, `serve`, `validate`, `bundle`, `doctor`, `status`, `login`, `logout`, `whoami`, `deploy`, `cloud`
- Deployment targets: Docker, Docker Compose, Kubernetes (Helm chart), AWS Lambda

[Unreleased]: https://github.com/instancez/instancez/compare/v0.0.21...HEAD
[0.0.21]: https://github.com/instancez/instancez/compare/v0.0.20...v0.0.21
[0.0.20]: https://github.com/instancez/instancez/compare/v0.0.19...v0.0.20
[0.0.19]: https://github.com/instancez/instancez/compare/v0.0.18...v0.0.19
[0.0.18]: https://github.com/instancez/instancez/compare/v0.0.17...v0.0.18
[0.0.17]: https://github.com/instancez/instancez/compare/v0.0.16...v0.0.17
[0.0.16]: https://github.com/instancez/instancez/compare/v0.0.15...v0.0.16
[0.0.15]: https://github.com/instancez/instancez/compare/v0.0.14...v0.0.15
[0.0.14]: https://github.com/instancez/instancez/compare/v0.0.13...v0.0.14
[0.0.13]: https://github.com/instancez/instancez/compare/v0.0.12...v0.0.13
[0.0.12]: https://github.com/instancez/instancez/compare/v0.0.11...v0.0.12
[0.0.11]: https://github.com/instancez/instancez/compare/v0.0.10...v0.0.11
[0.0.10]: https://github.com/instancez/instancez/compare/v0.0.9...v0.0.10
[0.0.9]: https://github.com/instancez/instancez/compare/v0.0.8...v0.0.9
[0.0.8]: https://github.com/instancez/instancez/compare/v0.0.7...v0.0.8
[0.0.7]: https://github.com/instancez/instancez/compare/v0.0.6...v0.0.7
[0.0.6]: https://github.com/instancez/instancez/compare/v0.0.5...v0.0.6
[0.0.5]: https://github.com/instancez/instancez/compare/v0.0.4...v0.0.5
[0.0.4]: https://github.com/instancez/instancez/compare/v0.0.3...v0.0.4
[0.0.3]: https://github.com/instancez/instancez/compare/v0.0.2...v0.0.3
[0.0.2]: https://github.com/instancez/instancez/compare/v0.0.1...v0.0.2
[0.0.1]: https://github.com/instancez/instancez/releases/tag/v0.0.1
