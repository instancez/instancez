---
title: Environment Variables
description: Complete environment variable reference for instancez.
---

## Required

Both API keys plus one database credential path — either the single superuser DSN or the scoped owner/auth pair — must be set before `inz serve` will start. `inz dev` generates the two keys for you on first run.

| Variable | Description |
|----------|-------------|
| `INSTANCEZ_DATABASE_URL` | Superuser Postgres DSN (e.g. `postgres://postgres:password@localhost:5432/mydb`). The CLI provisions all required roles (`instancez_owner`, `authenticator`, `anon`, `authenticated`, `service_role`) automatically on startup. This is what `inz init` scaffolds for local dev. URLs follow libpq rules: percent-encode `@` in passwords as `%40`, and bracket IPv6 hosts (`[::1]`). |
| `INSTANCEZ_OWNER_DATABASE_URL` + `INSTANCEZ_AUTH_DATABASE_URL` | Alternative to `INSTANCEZ_DATABASE_URL`: a pre-provisioned `instancez_owner` DSN and a pre-provisioned `authenticator` DSN, used instead of a superuser login. This is the path `inz init` writes into `.production.env`, and the one typically used in production where a superuser DSN isn't available. |
| `INSTANCEZ_PUBLISHABLE_KEY` | Publishable API key (value like `inz_publishable_…`). Client-safe, maps to the `anon` role, and is what client apps pass. Sent in the `apikey` header. Also settable with `--publishable-key`. |
| `INSTANCEZ_SECRET_KEY` | Secret API key (value like `inz_secret_…`). Server-side only, maps to `service_role`, and unlocks the admin API and dashboard login. Sent in the `apikey` header. Also settable with `--secret-key`. Leave unset to disable the admin routes (they return 404). |

## Config and watch

| Variable | Flag equivalent | Default | Description |
|----------|----------------|---------|-------------|
| `INSTANCEZ_CONFIG` | `--config` | `instancez.yaml` | Config source. Accepts a local file path or an `s3://bucket/key` or `gcs://bucket/key` URI. |
| `INSTANCEZ_BUNDLE` | `--bundle` | — | Bundle source (config + function source in one archive), built with `inz bundle`. Accepts a local path, `s3://bucket/key` or `gcs://bucket/key`. Takes the place of `INSTANCEZ_CONFIG` when set. |
| `INSTANCEZ_WATCH` | `--watch` | `false` | Re-apply config when the source changes. For S3 sources, polls on the watch interval. |
| `INSTANCEZ_WATCH_INTERVAL` | `--watch-interval` | `60s` | Poll interval for S3 config sources. Minimum 10 s. |

## Server

| Variable | Flag equivalent | Default | Description |
|----------|----------------|---------|-------------|
| `INSTANCEZ_PORT` | `--port` | `8080` (from config) | HTTP listen port. Overrides the value in `instancez.yaml`. |
| `INSTANCEZ_BASE_URL` | — | `http://localhost:<port>` | Base URL used to build links in auth emails (verification, magic link, password recovery). Set this to your public URL in production. |

## Database role names

By default instancez maps the fixed JWT wire values (`anon`, `authenticated`, `service_role`) to Postgres roles of the same names. These variables let you use different Postgres role names while keeping the JWT wire protocol unchanged.

| Variable | Default Postgres role | Description |
|----------|-----------------------|-------------|
| `INSTANCEZ_DB_AUTHENTICATOR_ROLE` | `authenticator` | Login role for the request pool |
| `INSTANCEZ_DB_ANON_ROLE` | `anon` | Role assumed for unauthenticated requests |
| `INSTANCEZ_DB_AUTHENTICATED_ROLE` | `authenticated` | Role assumed for requests with a valid user JWT |
| `INSTANCEZ_DB_SERVICE_ROLE` | `service_role` | Role assumed for requests authenticated with the secret key; has `BYPASSRLS` |
| `INSTANCEZ_DB_SEED_ROLE` | — (empty) | Optional Postgres role to run seed statements as. Unlike the roles above, there's no default — leave unset unless you have a specific seeding role provisioned. |

The JWT `role` claim values (`anon`, `authenticated`, `service_role`) are part of the Supabase wire protocol and are never renamed, regardless of the Postgres role names you configure here.

## Dashboard

| Variable | Flag equivalent | Default | Description |
|----------|----------------|---------|-------------|
| `INSTANCEZ_DASHBOARD` | `--dashboard` | `disabled` | Dashboard mode: `disabled`, `readonly`, or `readwrite`. Enable `readwrite` only in trusted environments. |
| `INSTANCEZ_DASHBOARD_WRITE_DOTENV` | `--dashboard-write-dotenv` | `false` | Allow the dashboard to write secrets to a `.env` file. Requires `INSTANCEZ_DOTENV_PATH`. |
| `INSTANCEZ_DOTENV_PATH` | `--dotenv-path` | — | Path to the `.env` file the dashboard may write when `INSTANCEZ_DASHBOARD_WRITE_DOTENV` is set. |

## Storage providers

Storage provider credentials are set in `instancez.yaml` under `providers.storage`. Use `${VAR}` interpolation to reference environment variables without hardcoding secrets:

```yaml
providers:
  storage:
    type: s3
    bucket: ${INSTANCEZ_S3_BUCKET}
    region: ${INSTANCEZ_S3_REGION}
    access_key_id: ${INSTANCEZ_S3_ACCESS_KEY_ID}
    secret_access_key: ${INSTANCEZ_S3_SECRET_ACCESS_KEY}
    endpoint: ${INSTANCEZ_S3_ENDPOINT}  # optional; for S3-compatible stores
```

instancez interpolates `${VAR}` references in `instancez.yaml` at load time. Any environment variable name works; the names above are conventions.

For Google Cloud Storage, set only the bucket; credentials come from Application Default Credentials:

```yaml
providers:
  storage:
    type: gcs
    bucket: ${INSTANCEZ_GCS_BUCKET}
```

These variables are read directly from the process environment (no YAML reference needed):

| Variable | Description |
|----------|-------------|
| `INSTANCEZ_STORAGE_KEY_PREFIX` | Optional prefix prepended to all object keys in the storage bucket. Useful for sharing a bucket across environments. |
| `INSTANCEZ_GCS_SIGNER_EMAIL` | (`gcs` only) Optional service account that signs URLs via IAM `signBlob`. Auto-detected on GKE and Cloud Run when unset. |

## Email providers

Email provider credentials follow the same YAML interpolation pattern:

```yaml
providers:
  email:
    type: resend
    api_key: ${INSTANCEZ_RESEND_API_KEY}
```

Set `INSTANCEZ_RESEND_API_KEY` (or any name you choose) in the environment and reference it in `instancez.yaml`.

## Config S3 credentials

When `INSTANCEZ_CONFIG` points to an S3 URI, a separate set of variables controls the S3 client used to fetch the config file. These are distinct from the storage-provider credentials above.

| Variable | Description |
|----------|-------------|
| `S3_REGION` | AWS region of the config bucket |
| `S3_ENDPOINT` | Custom endpoint for S3-compatible stores |
| `S3_ACCESS_KEY_ID` | Access key ID |
| `S3_SECRET_ACCESS_KEY` | Secret access key |

If these are unset, the S3 client falls back to the standard credential chain (IAM role, `~/.aws/credentials`, etc.).

## Code function secrets

Environment variables passed to code functions use the `INSTANCEZ_ENV_` prefix. Reference them in `instancez.yaml` under a function's `env:` block:

```yaml
functions:
  my-function:
    runtime: node
    file: functions/my-function.js
    env:
      STRIPE_SECRET_KEY: ${INSTANCEZ_ENV_STRIPE_SECRET_KEY}
      DATABASE_URL: ${INSTANCEZ_ENV_DATABASE_URL}
```

Only variables matching the pattern `INSTANCEZ_ENV_*` are forwarded to function workers. They are never written to the worker process environment directly; they are passed via a secure in-memory channel. Set them in the host environment (or `.production.env`) and reference them with `${INSTANCEZ_ENV_YOUR_KEY}` in the YAML.

## Realtime (serve)

Read by `inz serve` and `inz dev`. See [Realtime](/build/realtime/) for how the pieces fit.

| Variable | Default | Description |
|----------|---------|-------------|
| `INSTANCEZ_REALTIME_ENABLED` | `true` | `false` turns realtime off: every `/realtime/v1/*` route returns 404, writes capture nothing and no in-process gateway starts. The `realtime` schema is still migrated. |
| `INSTANCEZ_REALTIME_GATEWAY_URL` | — | Declares that a remote `inz gateway` serves the sockets. This turns off the in-process gateway. serve never dials the URL. Required on Lambda. |
| `INSTANCEZ_REALTIME_GATEWAY_SECRET` | — | This project's secret for gateway calls. For a remote gateway, print it with `inz gateway secret --host <host>`. With several serve replicas and in-process gateways, set the same value on every replica. |
| `INSTANCEZ_REALTIME_GATEWAY_SECRET_PREVIOUS` | — | Previous secret, still accepted while you rotate. |
| `INSTANCEZ_REALTIME_ADVERTISE_URL` | `http://<first non-loopback IP>:<port>` | URL other replicas use to reach this replica's in-process gateway. Set it when replicas cannot reach each other on that address. |
| `INSTANCEZ_REALTIME_CAP_MAX_CONNECTIONS` | unset | Ceiling on `realtime.limits.max_connections`, and its value when the YAML leaves it out. |
| `INSTANCEZ_REALTIME_CAP_MESSAGES_PER_SECOND` | unset | Ceiling on `realtime.limits.messages_per_second`, and its value when the YAML leaves it out. |
| `INSTANCEZ_REALTIME_CAP_MAX_PAYLOAD` | unset | Ceiling on `realtime.limits.max_payload`, in bytes, and its value when the YAML leaves it out. |
| `INSTANCEZ_REALTIME_CAP_CHANNELS_PER_CONNECTION` | unset | Ceiling on `realtime.limits.channels_per_connection`, and its value when the YAML leaves it out. |
| `INSTANCEZ_REALTIME_DB_POOL_MAX` | `8` | Most database connections realtime holds per serve replica, on its own pool. Minimum 1. The pool opens on first use. |
| `INSTANCEZ_REALTIME_DISPATCH_MODE` | `async` (`sync` on Lambda) | `async` delivers changes after the HTTP response. `sync` delivers before it. Lowercase only. |
| `INSTANCEZ_REALTIME_DISPATCH_QUEUE` | `4096` | Most change batches waiting for delivery per replica. Minimum 1. |
| `INSTANCEZ_REALTIME_DISPATCH_BATCH` | `500` | Most captured rows a worker folds into one delivery when changes queue up behind a busy one. Minimum 1. A policy error or timeout drops the whole merged batch, so set it to `1` to isolate deliveries. |
| `INSTANCEZ_REALTIME_DISPATCH_TIMEOUT` | `3s` | How long a write waits for a full queue, and how long one delivery may run, before it is dropped. Minimum `100ms`. |
| `INSTANCEZ_REALTIME_LEASE_TTL` | `30s` | How long a gateway's lease lasts. Gateways renew every third of it. Sockets on a crashed gateway leave presence after about this plus one sweep. Minimum `16s`. |
| `INSTANCEZ_REALTIME_SWEEP_INTERVAL` | `15s` | How often each replica sweeps rows left by dead gateways (on Lambda: at most this often, during requests). Minimum `1s`. |
| `INSTANCEZ_REALTIME_BINDING_CACHE_TTL` | `5s` | How long a replica caches a table's change subscriptions between writes. Minimum `1ms`. |

A cap lowers a YAML limit that is higher. `0` or unset means no cap. A value that is not a non-negative integer stops startup.

The realtime tuning and cap variables and the `INSTANCEZ_GATEWAY_*` socket knobs are validated at startup, even when `INSTANCEZ_REALTIME_ENABLED=false`. `INSTANCEZ_REALTIME_GATEWAY_URL` and the gateway secret are only checked when realtime is enabled.

### Connection math

Each serve replica holds up to `database.pool.max` (default 20, lowered by `INSTANCEZ_DB_POOL_MAX`) plus `INSTANCEZ_REALTIME_DB_POOL_MAX` (default 8). The realtime pool is opened only when realtime is used and idle-closed after `database.pool.idle_timeout` when set, otherwise after pgx's default of 30m. The owner pool adds up to 2 more, idle-closed after 10s. So N replicas hold up to N × 30 connections at the defaults. `inz gateway` holds none. If your host caps connections, budget both pools.

## Realtime gateway

Read by `inz gateway`. The gateway needs no database and no YAML.

| Variable | Flag equivalent | Default | Description |
|----------|----------------|---------|-------------|
| `INSTANCEZ_GATEWAY_UPSTREAM` | `--upstream` | required | `inz serve` base URL. May contain `{host}`, which is replaced by the client's host. |
| `INSTANCEZ_GATEWAY_MASTER_SECRET` | — | required | Master secret. Each project's serve secret is derived from it and the host. Never a flag, so it stays out of `ps`. |
| `INSTANCEZ_GATEWAY_MASTER_SECRET_PREVIOUS` | — | — | Previous master secret, still accepted while you rotate. |
| `INSTANCEZ_GATEWAY_FORWARD_HOST` | — | `false` | `true` sends the client's `Host` header to a fixed upstream. Needs an allowed-host list. |
| `INSTANCEZ_GATEWAY_ALLOWED_HOST_SUFFIXES` | — | — | Comma list such as `.example.com`. Required when the upstream has `{host}` or `INSTANCEZ_GATEWAY_FORWARD_HOST` is `true`. |
| `INSTANCEZ_GATEWAY_ALLOWED_HOSTS` | — | — | Comma list of exact extra hosts, for custom domains. |
| `INSTANCEZ_GATEWAY_SINGLE_HOST` | — | — | Accept only this host, with a fixed upstream. |
| `INSTANCEZ_GATEWAY_ADVERTISE_URL` | `--advertise-url` | `http://<first non-loopback IP>:<port>` | URL serve uses to call back `/send`. |
| `INSTANCEZ_GATEWAY_ID` | `--id` | hostname | Replica id. Use the pod name. |
| `INSTANCEZ_GATEWAY_FORWARD_TIMEOUT` | — | `30s` | Time allowed for one forward to serve. Long enough for a cold start. |
| `INSTANCEZ_GATEWAY_MAX_CONNECTIONS` | — | `20000` | Sockets per gateway process. Over it, upgrades get 503. |
| `INSTANCEZ_GATEWAY_MAX_CONNECTIONS_PER_HOST` | — | — | Sockets per host on this process, on top of the project's `max_connections`. |
| `INSTANCEZ_GATEWAY_DRAIN_SECONDS` | — | `60` | On SIGTERM, sockets close spread over this many seconds. |
| `INSTANCEZ_GATEWAY_HEARTBEAT_TIMEOUT` | — | `60s` | Closes a socket with no client frame for this long. Min `30s`, since supabase-js heartbeats every 25s. Also applies to the gateway inside `inz serve`. |
| `INSTANCEZ_GATEWAY_IDLE_TIMEOUT` | — | `10m` | Closes a socket that has joined no channel for this long. Min `1s`. Also applies to the gateway inside `inz serve`. |
| `INSTANCEZ_GATEWAY_OUTBOUND_QUEUE` | — | `1024` | Frames queued per socket before a slow consumer is closed. Min `16`. Memory is used only as the queue fills. Also applies to the gateway inside `inz serve`. |
| `PORT` | `--port` | `4001` | Listen port for WebSockets, `/send`, `/metrics`, `/live` and `/ready`. |

## Migrations

| Variable | Flag equivalent | Default | Description |
|----------|----------------|---------|-------------|
| `INSTANCEZ_MIGRATE` | `--migrate` | `false` | Run pending schema migrations on startup |
| `INSTANCEZ_ALLOW_DESTRUCTIVE` | `--allow-destructive` | `false` | Permit `DROP TABLE` and `DROP COLUMN` in migrations. `inz serve` rejects a plan that drops a table or column unless this is set. `inz dev` permits drops regardless and logs each one. |
| `INSTANCEZ_MIGRATE_LOCK_TIMEOUT` | `--migrate-lock-timeout` | `5s` | Longest an `inz serve` migration statement waits for a table lock before the migration fails. `0` disables the limit; otherwise 1ms to about 24 days. |

## Telemetry

| Variable | Description |
|----------|-------------|
| `INSTANCEZ_TELEMETRY_DISABLED` | Set to `1`, `true`, `yes`, or `on` to turn off CLI telemetry. Same as `--no-telemetry` on every run. |
| `DO_NOT_TRACK` | Same effect, using the common Do Not Track convention. |
| `INSTANCEZ_TELEMETRY_DEBUG` | Set to `1` to print each telemetry event to stderr instead of sending it. |

See [Telemetry](/telemetry/) for what is collected.

## Cloud

| Variable | Description |
|----------|-------------|
| `INSTANCEZ_CLOUD_API` | Overrides the cloud API base URL used by `inz cloud` commands. Defaults to `https://my.instancez.ai/api`. |
| `INSTANCEZ_CLOUD_PAT` | Personal access token for `inz cloud` commands, read directly from the environment. Lets CI authenticate without a `~/.instancez/credentials` file — see [Cloud deploys](/deploy/cloud/). |
