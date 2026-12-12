package app

import (
	"fmt"
	"slices"
	"strings"

	"github.com/instancez/instancez/internal/domain"
)

var realtimeStateTables = []string{"gateways", "subscriptions", "bindings", "binding_gen", "presence", "messages"}

// generateRealtimeSchema emits the realtime schema, state tables, messages and table grants.
func generateRealtimeSchema(roles domain.Roles) []string {
	all := "realtime." + strings.Join(realtimeStateTables, ", realtime.")
	apiRoles := apiRoleList(roles)
	users := roles.Anon + ", " + roles.Authenticated
	return []string{
		`CREATE SCHEMA IF NOT EXISTS realtime;`,
		`CREATE TABLE IF NOT EXISTS realtime.gateways (
  id text PRIMARY KEY,
  boot text NOT NULL,
  url text NOT NULL,
  lease_expires timestamptz NOT NULL
);`,
		`CREATE TABLE IF NOT EXISTS realtime.subscriptions (
  conn_id text NOT NULL,
  topic text NOT NULL,
  private boolean NOT NULL,
  join_ref text NOT NULL,
  gateway_id text NOT NULL,
  boot text NOT NULL,
  vsn text NOT NULL,
  role text NOT NULL,
  user_id uuid,
  email text,
  claims jsonb NOT NULL DEFAULT '{}',
  token_exp timestamptz,
  self boolean NOT NULL DEFAULT false,
  ack boolean NOT NULL DEFAULT false,
  presence_enabled boolean NOT NULL DEFAULT false,
  presence_key text,
  can_read boolean NOT NULL DEFAULT true,
  can_write boolean NOT NULL DEFAULT true,
  can_persist boolean NOT NULL DEFAULT false,
  can_presence_read boolean NOT NULL DEFAULT true,
  can_presence_write boolean NOT NULL DEFAULT true,
  presence_calls int NOT NULL DEFAULT 0,
  presence_window timestamptz,
  joined_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (conn_id, topic)
);`,
		`CREATE INDEX IF NOT EXISTS subscriptions_topic_idx ON realtime.subscriptions (topic, private);`,
		`CREATE INDEX IF NOT EXISTS subscriptions_gateway_idx ON realtime.subscriptions (gateway_id);`,
		`CREATE TABLE IF NOT EXISTS realtime.bindings (
  conn_id text NOT NULL,
  topic text NOT NULL,
  ord smallint NOT NULL,
  id integer NOT NULL,
  event text NOT NULL,
  schema_name text NOT NULL,
  table_name text NOT NULL,
  filter text,
  columns text[],
  PRIMARY KEY (conn_id, topic, ord),
  FOREIGN KEY (conn_id, topic) REFERENCES realtime.subscriptions ON DELETE CASCADE
);`,
		`CREATE INDEX IF NOT EXISTS bindings_table_idx ON realtime.bindings (schema_name, table_name);`,
		`CREATE TABLE IF NOT EXISTS realtime.binding_gen (
  schema_name text NOT NULL,
  table_name text NOT NULL,
  gen bigint NOT NULL DEFAULT 1,
  PRIMARY KEY (schema_name, table_name)
);`,
		`CREATE TABLE IF NOT EXISTS realtime.presence (
  conn_id text NOT NULL,
  topic text NOT NULL,
  private boolean NOT NULL,
  key text NOT NULL,
  phx_ref text NOT NULL,
  meta jsonb NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (conn_id, topic)
);`,
		`CREATE INDEX IF NOT EXISTS presence_topic_idx ON realtime.presence (topic, private);`,
		`CREATE TABLE IF NOT EXISTS realtime.messages (
  topic text NOT NULL,
  extension text NOT NULL,
  payload jsonb,
  event text,
  private boolean DEFAULT false,
  updated_at timestamp NOT NULL DEFAULT timezone('utc', clock_timestamp()),
  inserted_at timestamp NOT NULL DEFAULT timezone('utc', clock_timestamp()),
  id uuid NOT NULL DEFAULT gen_random_uuid(),
  binary_payload bytea,
  skip_broadcast boolean NOT NULL DEFAULT false,
  expires_at timestamp,
  PRIMARY KEY (id, inserted_at),
  CONSTRAINT messages_payload_xor CHECK (payload IS NULL OR binary_payload IS NULL)
) PARTITION BY RANGE (inserted_at);`,
		`CREATE INDEX IF NOT EXISTS messages_replay_index ON realtime.messages
  (topic, inserted_at DESC, (COALESCE(expires_at, 'infinity'::timestamp)))
  WHERE extension = 'broadcast' AND private = true;`,
		fmt.Sprintf(`GRANT USAGE ON SCHEMA realtime TO %s;`, apiRoles),
		fmt.Sprintf(`REVOKE ALL ON %s FROM %s;`, all, users),
		fmt.Sprintf(`GRANT ALL ON %s TO %s;`, all, roles.Service),
		fmt.Sprintf(`GRANT SELECT, INSERT (id, topic, extension, payload, event, private, binary_payload) ON realtime.messages TO %s;`, users),
	}
}

// generateRealtimeFunctions emits the realtime SQL functions; grants come from generateRealtimeFunctionGrants.
func generateRealtimeFunctions() []string {
	return []string{
		`CREATE OR REPLACE FUNCTION realtime.topic() RETURNS text LANGUAGE sql STABLE AS
$$ select nullif(current_setting('realtime.topic', true), '')::text $$;`,

		`CREATE OR REPLACE FUNCTION realtime._ensure_partition(ts timestamp DEFAULT timezone('utc', now()))
RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
DECLARE
  d date := ts::date;
  part text := 'messages_' || to_char(ts, 'YYYY_MM_DD');
BEGIN
  IF ts IS NULL OR ts < timezone('utc', now()) - interval '30 days' OR ts > timezone('utc', now()) + interval '30 days' THEN
    RAISE EXCEPTION 'realtime partition out of range: %', ts USING ERRCODE = '22008';
  END IF;
  IF to_regclass('realtime.' || part) IS NOT NULL THEN RETURN; END IF;
  PERFORM pg_advisory_xact_lock(hashtext('realtime.partition'));
  EXECUTE format('CREATE TABLE IF NOT EXISTS realtime.%I PARTITION OF realtime.messages FOR VALUES FROM (%L) TO (%L)',
    part, d, d + 1);
END $$;`,

		`CREATE OR REPLACE FUNCTION realtime.maintain() RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
DECLARE
  today date := timezone('utc', now())::date;
  r record;
BEGIN
  FOR i IN -1 .. 3 LOOP
    PERFORM realtime._ensure_partition((today + i)::timestamp);
  END LOOP;
  FOR r IN
    SELECT c.oid::regclass::text AS name,
           substring(pg_get_expr(c.relpartbound, c.oid) from 'TO \(''([^'']+)''\)')::timestamp AS upper_bound
    FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
    WHERE i.inhparent = 'realtime.messages'::regclass
  LOOP
    IF r.upper_bound < timezone('utc', now()) - interval '72 hours' THEN
      EXECUTE format('DROP TABLE %s', r.name);
    END IF;
  END LOOP;
END $$;`,

		`CREATE OR REPLACE FUNCTION realtime._probe(p_topic text, p_ext text[]) RETURNS uuid[]
LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog AS $$
  WITH ins AS (
    INSERT INTO realtime.messages (topic, extension, private, skip_broadcast, inserted_at, expires_at)
    SELECT p_topic, e, true, true, current_setting('realtime.probe_ts')::timestamp, '-infinity'::timestamp
    FROM unnest(p_ext) e
    RETURNING id)
  SELECT array_agg(id) FROM ins $$;`,

		`CREATE OR REPLACE FUNCTION realtime._seal_probe() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
  NEW.skip_broadcast := true;
  NEW.expires_at := '-infinity'::timestamp;
  RETURN NEW;
END $$;`,

		`DO $$ BEGIN
IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = 'realtime.messages'::regclass AND tgname = 'inz_rt_probe') THEN
  CREATE TRIGGER inz_rt_probe BEFORE INSERT ON realtime.messages FOR EACH ROW
    WHEN (current_setting('realtime.probe_write', true) = 'on') EXECUTE FUNCTION realtime._seal_probe();
END IF;
END $$;`,

		`CREATE OR REPLACE FUNCTION realtime.authorize(p_topic text, p_read text[], p_write text[],
  OUT read_ok boolean[], OUT write_ok boolean[])
LANGUAGE plpgsql SET search_path = pg_catalog AS $$
DECLARE
  ids uuid[];
  probe_ts timestamp := timezone('utc', clock_timestamp());
BEGIN
  PERFORM set_config('realtime.topic', p_topic, true);
  PERFORM set_config('realtime.probe_ts', probe_ts::text, true);
  PERFORM realtime._ensure_partition(probe_ts);
  ids := realtime._probe(p_topic, p_read);
  read_ok := ARRAY(
    SELECT EXISTS (SELECT 1 FROM realtime.messages m
                   WHERE m.inserted_at = probe_ts AND m.id = ANY (ids) AND m.extension = p_read[k])
    FROM generate_subscripts(p_read, 1) k ORDER BY k);
  write_ok := '{}';
  PERFORM set_config('realtime.probe_write', 'on', true);
  FOR i IN 1 .. coalesce(array_length(p_write, 1), 0) LOOP
    BEGIN
      INSERT INTO realtime.messages (topic, extension, private) VALUES (p_topic, p_write[i], true);
      write_ok := write_ok || true;
    EXCEPTION WHEN insufficient_privilege THEN
      write_ok := write_ok || false;
    END;
  END LOOP;
  PERFORM set_config('realtime.probe_write', 'off', true);
END $$;`,
	}
}

// generateRealtimeFunctionGrants limits the SECURITY DEFINER helpers; call after generateRealtimeFunctions.
func generateRealtimeFunctionGrants(roles domain.Roles) []string {
	apiRoles := apiRoleList(roles)
	return []string{
		`REVOKE ALL ON FUNCTION realtime.maintain() FROM PUBLIC;`,
		fmt.Sprintf(`GRANT EXECUTE ON FUNCTION realtime.maintain() TO %s;`, roles.Service),
		`REVOKE ALL ON FUNCTION realtime._ensure_partition(timestamp), realtime._probe(text, text[]) FROM PUBLIC;`,
		fmt.Sprintf(`GRANT EXECUTE ON FUNCTION realtime._ensure_partition(timestamp), realtime._probe(text, text[]) TO %s;`, apiRoles),
		fmt.Sprintf(`GRANT EXECUTE ON FUNCTION realtime.topic(), realtime.authorize(text, text[], text[]) TO %s;`, apiRoles),
	}
}

const realtimeMaintainStatement = `SELECT realtime.maintain();`

// realtimeEnableRLS enables RLS only when off, so boot never relocks the table.
const realtimeEnableRLS = `DO $$ BEGIN
IF NOT (SELECT relrowsecurity FROM pg_class WHERE oid = 'realtime.messages'::regclass) THEN
  ALTER TABLE realtime.messages ENABLE ROW LEVEL SECURITY;
END IF;
END $$;`

func realtimeProvisioning(roles domain.Roles) []string {
	ddl := generateRealtimeSchema(roles)
	ddl = append(ddl, generateRealtimeFunctions()...)
	return append(ddl, generateRealtimeFunctionGrants(roles)...)
}

func realtimePolicyName(op string, i int) string {
	return fmt.Sprintf("realtime_messages_%s_%d", op, i)
}

// generateRealtimePolicies enables RLS on realtime.messages and recreates every configured policy.
func generateRealtimePolicies(rt *domain.Realtime) []string {
	ddl := []string{`ALTER TABLE realtime.messages ENABLE ROW LEVEL SECURITY;`}
	if rt == nil {
		return ddl
	}
	for i, p := range rt.Policies {
		kind := "PERMISSIVE"
		if p.Type == "restrictive" {
			kind = "RESTRICTIVE"
		}
		exts := "broadcast,presence"
		if len(p.Extensions) > 0 {
			exts = strings.Join(p.Extensions, ",")
		}
		ext := fmt.Sprintf("extension = ANY ('{%s}')", exts)
		for _, op := range p.Operations {
			var clause string
			switch op {
			case "select":
				clause = fmt.Sprintf("USING (%s AND (%s))", ext, p.Using)
			case "insert":
				clause = fmt.Sprintf("WITH CHECK (%s AND (%s))", ext, p.WithCheck)
			default:
				continue
			}
			name := realtimePolicyName(op, i)
			ddl = append(ddl,
				fmt.Sprintf("DROP POLICY IF EXISTS %s ON realtime.messages;", name),
				fmt.Sprintf("CREATE POLICY %s ON realtime.messages AS %s FOR %s %s;", name, kind, strings.ToUpper(op), clause))
		}
	}
	return ddl
}

func realtimePolicyNames(c *domain.Config) []string {
	if c == nil || c.Realtime == nil {
		return nil
	}
	var names []string
	for i, p := range c.Realtime.Policies {
		for _, op := range p.Operations {
			names = append(names, realtimePolicyName(op, i))
		}
	}
	return names
}

// diffRemovedRealtimePolicies drops policies the new config no longer generates.
func diffRemovedRealtimePolicies(old, new *domain.Config) []string {
	kept := realtimePolicyNames(new)
	var ddl []string
	for _, name := range realtimePolicyNames(old) {
		if !slices.Contains(kept, name) {
			ddl = append(ddl, fmt.Sprintf("DROP POLICY IF EXISTS %s ON realtime.messages;", name))
		}
	}
	return ddl
}
