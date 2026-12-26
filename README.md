<div align="center">

<img src="docs/site/src/assets/logo-readme.svg" alt="instancez" width="120" />

# instancez

**instancez is an open-source backend as a service (BaaS) for Postgres that works with supabase-js, self-hosted or managed on instancez Cloud.**

A single-binary, drop-in replacement for Supabase, defined in one YAML file.

[![CI](https://github.com/instancez/instancez/actions/workflows/ci.yml/badge.svg)](https://github.com/instancez/instancez/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/instancez/instancez)](https://github.com/instancez/instancez/releases)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

[Quick start](#quick-start) · [Docs](https://docs.instancez.ai) · [Roadmap](https://roadmap.instancez.ai/) · [Feature parity](#feature-parity)

</div>

## Why instancez?

- **One YAML file is the schema.** Edit `instancez.yaml` and instancez diffs it against the live database, applying just the delta migration, with no migration files to write or run by hand. Drops need `--allow-destructive` under `inz serve`.
- **Compatible with Supabase clients** (`@supabase/supabase-js`, and others). Point your existing client at instancez and it works: auth, PostgREST-style REST, RPC, storage, functions and [Realtime](https://docs.instancez.ai/build/realtime/).
- **Runs anywhere.** One self-contained, portable binary — locally, in Docker, on a VM, or on AWS Lambda.
- **LLM-friendly.** A simple, easy-to-understand YAML schema — tables, RLS, storage, RPC, functions — one file an LLM (or teammate) can read end to end.

<p align="center">
  <img src="docs/site/src/assets/demo.gif" alt="instancez.yaml next to inz dev booting, then a live supabase-js todo app: anonymous sign-in, then insert/update/delete, with the driving code highlighted in sync" /><br>
  <sub><em><code>instancez.yaml</code> and <code>inz dev</code> booting, then a live supabase-js app: anonymous sign-in, then insert / update / delete.</em></sub>
</p>

<p align="center">
  <img src="docs/site/src/assets/dashboard.gif" alt="instancez dashboard: adding a table field and a storage bucket, each save reviewed as a live diff of instancez.yaml before it's applied" /><br>
  <sub><em>The built-in dashboard at <code>/dashboard</code>. Under <code>inz dev</code>, schema edits write back to <code>instancez.yaml</code> as a diff you review before it applies.</em></sub>
</p>

---

## Quick start

```bash
# macOS / Linux
curl -fsSL https://get.instancez.ai | sh

# Windows (PowerShell):
irm https://get.instancez.ai/windows | iex
```

`inz` sends anonymous usage and error telemetry. Turn it off with `inz telemetry disable` or `INSTANCEZ_TELEMETRY_DISABLED=1`. See [what is collected](https://docs.instancez.ai/telemetry/).

Or build from source. This needs Go 1.26.11+ and Node 22+. The dashboard is embedded into the binary, so build it before the Go install:

```bash
git clone https://github.com/instancez/instancez.git
cd instancez
(cd dashboard && npm ci && npm run build) && go install ./cmd/inz
```

```bash
mkdir my-app && cd my-app
inz init                # or start from a template: inz init --template blog (list: inz init --list-templates)
inz dev --embedded-pg   # no Postgres to install; or drop the flag and set INSTANCEZ_DATABASE_URL to use your own

# you can run the following command or watch the output of the previous command for your secret key and publishable key
cat .development.env    # in a separate terminal — publishable + secret keys, generated on first run
```

`inz dev` provisions the Postgres roles, applies the schema, and serves the API at `http://localhost:8080`. Editing `instancez.yaml` re-applies the schema automatically.

## What's in the YAML?

Here's the whole app `inz init` scaffolds (`instancez.yaml`, comments trimmed):

```yaml
version: 1

project:
  name: "my-app"

providers:
  storage:
    type: local

auth:
  jwt_expiry: 15m
  refresh_token_expiry: 7d
  email:
    verify_email: false

tables:
  profiles:
    rls_enabled: true
    fields:
      - name: id
        primary_key: true
        foreign_key:
          references: auth.users.id
          on_delete: cascade
      - name: name
        type: text
        required: true
      - name: avatar_path      # path in the avatars bucket below, under <user id>/
        type: text

    rls:
      # Profiles are readable by anyone signed in; users manage only their own.
      - operations: [select]
        using: "auth.is_authenticated()"
      - operations: [insert]
        with_check: "id = auth.uid()"
      - operations: [update]
        using: "id = auth.uid()"
        with_check: "id = auth.uid()"
      - operations: [delete]
        using: "id = auth.uid()"

  todos:
    rls_enabled: true
    fields:
      - name: id
        type: bigserial
        primary_key: true
      - name: user_id
        foreign_key:
          references: auth.users.id
          on_delete: cascade
      - name: title
        type: text
        required: true
      - name: status
        type: text
        required: true
        enum: [pending, active, done]
        default: pending
      - name: created_at
        type: timestamptz
        required: true
        default: now()
    rls:
      - operations: [select, insert, update, delete]
        using: "user_id = auth.uid()"
        with_check: "user_id = auth.uid()"

storage:
  avatars:
    public: true
    max_size: 5MB
    types: [image/*]
    rls:
      - operations: [select]
        using: "auth.is_authenticated()"
      - operations: [insert]
        with_check: "name LIKE auth.uid()::text || '/%'"
      - operations: [update]
        using: "name LIKE auth.uid()::text || '/%'"
        with_check: "name LIKE auth.uid()::text || '/%'"
      - operations: [delete]
        using: "name LIKE auth.uid()::text || '/%'"

functions:
  todos:
    runtime: node
    file: functions/todos.js
    auth_required: true
```

Query it with `supabase-js`:

```js
import { createClient } from '@supabase/supabase-js'

const supabase = createClient('http://localhost:8080', process.env.INSTANCEZ_PUBLISHABLE_KEY)

const { data, error } = await supabase
  .from('todos')
  .select('*')
```

Or with `curl`:

```bash
curl 'http://localhost:8080/rest/v1/todos?select=*' \
  -H "apikey: $INSTANCEZ_PUBLISHABLE_KEY"
```

The scaffolded `todos` table has a `user_id = auth.uid()` RLS policy, so rows are scoped to the signed-in user. To read without signing in while you experiment, set `using: "true"` on the policy in `instancez.yaml`.

## Coding agents

The repo ships an [agent skill](skills/instancez/SKILL.md) that teaches your coding agent the YAML syntax, RLS patterns, and the `inz` CLI. Install it into your project with the [skills CLI](https://github.com/vercel-labs/skills), which supports Claude Code, Codex, Cursor, OpenCode, Gemini CLI, Copilot, and more:

```bash
npx skills add instancez/instancez                  # auto-detects your agents
npx skills add instancez/instancez -a codex         # or target one explicitly
```

Claude Code users can install it as a plugin instead:

```
/plugin marketplace add instancez/instancez
/plugin install instancez@instancez
```

For any other agent, the skill is a single Markdown file: drop [`SKILL.md`](skills/instancez/SKILL.md) into your project and reference it from `AGENTS.md`. Details in the [Coding Agents docs](https://docs.instancez.ai/coding-agents/).

## Hosting and Deployment

**Self-host it yourself:**

```bash
inz serve
```

Secrets load automatically from `.production.env` if present, alongside the regular process environment.

**Or deploy to instancez Cloud:**

```bash
inz cloud deploy   # push instancez.yaml straight to a managed project
```

Self-hosting also runs on [Docker](https://docs.instancez.ai/deploy/docker/), [Kubernetes](https://docs.instancez.ai/deploy/kubernetes/), [AWS Lambda](https://docs.instancez.ai/deploy/lambda/), or a [bare VM](https://docs.instancez.ai/deploy/self-hosted/). [More on deployment →](https://docs.instancez.ai/deploy/docker/)

## Feature parity

| | instancez | Supabase |
| --- | --- | --- |
| Auth (password, magic link, OTP, anonymous, OAuth, TOTP MFA) | Yes (no phone/SMS) | Yes |
| PostgREST-style REST API | Yes | Yes |
| SQL functions (RPC) | Yes | Yes |
| JavaScript functions | Yes (Node.js) | Yes (Deno) |
| Storage (local or S3, RLS, signed URLs, image resize) | Yes (JPEG/PNG only, no WebP/AVIF) | Yes |
| Row-Level Security (RLS) | Yes | Yes |
| [Realtime](https://docs.instancez.ai/build/realtime/) (changes, broadcast, presence) | Yes, with [some differences](https://docs.instancez.ai/supabase-compatibility/#realtime). Lambda needs a separate `inz gateway`. | Yes |
| Schema definition | One declarative YAML file | SQL migrations + dashboard |
| Self-host footprint | One binary + Postgres | Multi-container stack |
| OAuth providers built in | Google, GitHub, Apple | Many |

## Examples

[`docs/examples/gearstore`](docs/examples/gearstore) is a full, runnable project: a React storefront talking to instancez over `@supabase/supabase-js`, exercising auth, RLS, and querying end to end. `docker compose up --build` gets you a working app with seeded data.

The docs also walk through two smaller builds start to finish: an [ecommerce store](https://docs.instancez.ai/examples/ecommerce-store/) with Stripe Checkout, and a [file gallery](https://docs.instancez.ai/examples/file-gallery/) with direct-to-S3 uploads.

## Documentation

Full docs live at **[docs.instancez.ai](https://docs.instancez.ai)**:

- [Quick start](https://docs.instancez.ai/quick-start/)
- [Tables and schema](https://docs.instancez.ai/build/schema/)
- [Auth](https://docs.instancez.ai/build/auth/)
- [RLS policies](https://docs.instancez.ai/build/rls/)
- [Querying](https://docs.instancez.ai/build/querying/)
- [Supabase SDK compatibility](https://docs.instancez.ai/supabase-compatibility/)
- [Deploy](https://docs.instancez.ai/deploy/docker/)

## Contributing

Contributions are welcome. Start with [CONTRIBUTING.md](CONTRIBUTING.md) for the dev setup, the test loop, and how the codebase is laid out. Bug reports and feature requests go through the [issue templates](.github/ISSUE_TEMPLATE).

## Security

Found a vulnerability? Please follow the private disclosure process in [SECURITY.md](SECURITY.md) rather than opening a public issue.

## License

Apache License 2.0, see [LICENSE](LICENSE). Contributions are covered by the [Contributor License Agreement](CLA.md).
