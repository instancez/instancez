package app

import (
	"crypto/md5"
	"fmt"
	"slices"
	"strconv"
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
		`CREATE UNLOGGED TABLE IF NOT EXISTS realtime.gateways (
  id text PRIMARY KEY,
  boot text NOT NULL,
  url text NOT NULL,
  lease_expires timestamptz NOT NULL
);`,
		`CREATE UNLOGGED TABLE IF NOT EXISTS realtime.subscriptions (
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
  host text NOT NULL DEFAULT '',
  PRIMARY KEY (conn_id, topic)
);`,
		`DO $$ BEGIN
IF NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'realtime.subscriptions'::regclass AND attname = 'host' AND NOT attisdropped) THEN
  ALTER TABLE realtime.subscriptions ADD COLUMN host text NOT NULL DEFAULT '';
END IF;
END $$;`,
		createIndexOnce("subscriptions_topic_idx", `CREATE INDEX subscriptions_topic_idx ON realtime.subscriptions (topic, private);`),
		createIndexOnce("subscriptions_gateway_idx", `CREATE INDEX subscriptions_gateway_idx ON realtime.subscriptions (gateway_id);`),
		`CREATE UNLOGGED TABLE IF NOT EXISTS realtime.bindings (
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
		createIndexOnce("bindings_table_idx", `CREATE INDEX bindings_table_idx ON realtime.bindings (schema_name, table_name);`),
		`CREATE TABLE IF NOT EXISTS realtime.binding_gen (
  schema_name text NOT NULL,
  table_name text NOT NULL,
  gen bigint NOT NULL DEFAULT 1,
  PRIMARY KEY (schema_name, table_name)
);`,
		`CREATE UNLOGGED TABLE IF NOT EXISTS realtime.presence (
  conn_id text NOT NULL,
  topic text NOT NULL,
  private boolean NOT NULL,
  key text NOT NULL,
  phx_ref text NOT NULL,
  meta jsonb NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (conn_id, topic)
);`,
		createIndexOnce("presence_topic_idx", `CREATE INDEX presence_topic_idx ON realtime.presence (topic, private);`),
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
		realtimeMessagesLayoutCheck,
		createIndexOnce("messages_replay_index", `CREATE INDEX messages_replay_index ON realtime.messages
  (topic, inserted_at DESC, (COALESCE(expires_at, 'infinity'::timestamp)))
  WHERE extension = 'broadcast' AND private = true;`),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA realtime TO %s;`, apiRoles),
		fmt.Sprintf(`REVOKE ALL ON %s FROM %s;`, all, users),
		fmt.Sprintf(`GRANT ALL ON %s TO %s;`, all, roles.Service),
		fmt.Sprintf(`GRANT SELECT, INSERT (id, topic, extension, payload, event, private, binary_payload) ON realtime.messages TO %s;`, users),
	}
}

// createIndexOnce skips CREATE INDEX when the index exists, since even IF NOT EXISTS takes a table lock.
func createIndexOnce(name, ddl string) string {
	return fmt.Sprintf("DO $$ BEGIN\nIF to_regclass('realtime.%s') IS NULL THEN\n  %s\nEND IF;\nEND $$;", name, ddl)
}

const realtimeNeedsUnlogged = `SELECT EXISTS (SELECT 1 FROM pg_class WHERE relpersistence = 'p'
  AND oid IN ('realtime.bindings'::regclass, 'realtime.subscriptions'::regclass, 'realtime.gateways'::regclass, 'realtime.presence'::regclass)) AS need`

// realtimeSetUnlogged locks in runtime order to avoid deadlocks; bindings converts before subscriptions, which it references.
const realtimeSetUnlogged = `LOCK TABLE realtime.subscriptions, realtime.bindings, realtime.presence, realtime.gateways IN ACCESS EXCLUSIVE MODE;
ALTER TABLE realtime.bindings SET UNLOGGED;
ALTER TABLE realtime.subscriptions SET UNLOGGED;
ALTER TABLE realtime.gateways SET UNLOGGED;
ALTER TABLE realtime.presence SET UNLOGGED`

const realtimeMessagesLayoutCheck = `DO $$ BEGIN
IF (SELECT count(*) FROM pg_attribute WHERE attrelid = 'realtime.messages'::regclass AND attname IN ('skip_broadcast', 'binary_payload', 'expires_at') AND NOT attisdropped) < 3 THEN
  RAISE EXCEPTION 'realtime.messages has a foreign layout (missing skip_broadcast, binary_payload or expires_at), probably from a Supabase restore: run DROP SCHEMA realtime CASCADE (or rename the schema) and restart' USING ERRCODE = '55000';
END IF;
END $$;`

// generateRealtimeFunctions emits the realtime SQL functions; grants come from generateRealtimeFunctionGrants.
func generateRealtimeFunctions(roles domain.Roles) []string {
	return []string{
		`CREATE OR REPLACE FUNCTION realtime.topic() RETURNS text LANGUAGE sql STABLE AS
$$ select nullif(current_setting('realtime.topic', true), '')::text $$;`,

		strings.ReplaceAll(`CREATE OR REPLACE FUNCTION realtime._ensure_partition(ts timestamp DEFAULT timezone('utc', now()))
RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
DECLARE
  d date := ts::date;
  part text := 'messages_' || to_char(ts, 'YYYY_MM_DD');
  ctx text;
BEGIN
  GET DIAGNOSTICS ctx = PG_CONTEXT;
  IF session_user <> current_user AND current_setting('role') <> '@SERVICE@' AND ctx !~ 'PL/pgSQL function realtime\.(_send|authorize|maintain)\(' THEN
    RAISE EXCEPTION 'permission denied for function _ensure_partition' USING ERRCODE = '42501';
  END IF;
  IF ts IS NULL OR ts < timezone('utc', now()) - interval '30 days' OR ts > timezone('utc', now()) + interval '30 days' THEN
    RAISE EXCEPTION 'realtime partition out of range: %', ts USING ERRCODE = '22008';
  END IF;
  IF to_regclass('realtime.' || part) IS NOT NULL THEN RETURN; END IF;
  PERFORM pg_advisory_xact_lock(hashtext('realtime.partition'));
  EXECUTE format('CREATE TABLE IF NOT EXISTS realtime.%I PARTITION OF realtime.messages FOR VALUES FROM (%L) TO (%L)',
    part, d, d + 1);
END $$;`, "@SERVICE@", strings.ReplaceAll(roles.Service, "'", "''")),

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

		`CREATE OR REPLACE FUNCTION realtime._send(p_payload jsonb, p_binary bytea, p_event text, p_topic text, p_private boolean)
RETURNS void LANGUAGE plpgsql SET search_path = pg_catalog AS $$
DECLARE
  generated_id uuid := gen_random_uuid();
BEGIN
  IF p_topic IS NULL OR p_topic = '' THEN
    RAISE EXCEPTION 'realtime.send: topic must not be empty' USING ERRCODE = '22023';
  END IF;
  IF p_event IS NULL OR octet_length(p_event) NOT BETWEEN 1 AND 255 THEN
    RAISE EXCEPTION 'realtime.send: event must be 1 to 255 bytes' USING ERRCODE = '22023';
  END IF;
  IF p_payload IS NOT NULL AND jsonb_typeof(p_payload) = 'object' AND NOT p_payload ? 'id' THEN
    p_payload := jsonb_set(p_payload, '{id}', to_jsonb(generated_id));
  END IF;
  PERFORM realtime._ensure_partition();
  PERFORM set_config('realtime.topic', p_topic, true);
  BEGIN
    INSERT INTO realtime.messages (id, payload, binary_payload, event, topic, private, extension)
    VALUES (generated_id, p_payload, p_binary, p_event, p_topic, p_private, 'broadcast');
  EXCEPTION WHEN insufficient_privilege THEN
    RAISE WARNING 'WarnSendingBroadcastMessage: %', SQLERRM;
  END;
END $$;`,

		`CREATE OR REPLACE FUNCTION realtime.send(payload jsonb, event text, topic text, private boolean DEFAULT true)
RETURNS void LANGUAGE sql SET search_path = pg_catalog AS $$
  SELECT realtime._send(payload, NULL, event, topic, private) $$;`,

		`CREATE OR REPLACE FUNCTION realtime.send_binary(payload bytea, event text, topic text, private boolean DEFAULT true)
RETURNS void LANGUAGE sql SET search_path = pg_catalog AS $$
  SELECT realtime._send(NULL, payload, event, topic, private) $$;`,

		`CREATE OR REPLACE FUNCTION realtime.broadcast_changes(topic_name text, event_name text, operation text,
  table_name text, table_schema text, new record, old record, level text DEFAULT 'ROW')
RETURNS void LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
  IF level = 'STATEMENT' THEN
    RAISE EXCEPTION 'function can only be triggered for each row, not for each statement';
  END IF;
  IF operation IS NULL OR operation NOT IN ('INSERT', 'UPDATE', 'DELETE') THEN
    RAISE EXCEPTION 'Unexpected operation type: %', operation;
  END IF;
  PERFORM realtime.send(
    jsonb_build_object('old_record', old, 'record', new, 'operation', operation, 'table', table_name, 'schema', table_schema),
    event_name, topic_name);
END $$;`,

		`CREATE OR REPLACE FUNCTION realtime._probe(p_topic text, p_ext text[]) RETURNS uuid[]
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
DECLARE
  ctx text;
  ids uuid[];
BEGIN
  GET DIAGNOSTICS ctx = PG_CONTEXT;
  IF session_user <> current_user AND ctx !~ 'PL/pgSQL function realtime\.authorize\(' THEN
    RAISE EXCEPTION 'permission denied for function _probe' USING ERRCODE = '42501';
  END IF;
  WITH ins AS (
    INSERT INTO realtime.messages (topic, extension, private, skip_broadcast, inserted_at, expires_at)
    SELECT p_topic, e, true, true, current_setting('realtime.probe_ts')::timestamp, '-infinity'::timestamp
    FROM unnest(p_ext) e
    RETURNING id)
  SELECT array_agg(id) INTO ids FROM ins;
  RETURN ids;
END $$;`,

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
		realtimeJoinFunction,
		realtimePresenceFunction,
	}
}

// realtimeJoinFunction runs a channel join under the topic locks.
const realtimeJoinFunction = `CREATE OR REPLACE FUNCTION realtime._join(p jsonb) RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog AS $$
DECLARE
  v_conn text := p->>'conn_id';
  v_topic text := p->>'topic';
  v_private boolean := (p->>'private')::boolean;
  v_max int := coalesce((p->>'max_channels')::int, 0);
  v_pres jsonb; v_old jsonb; v_old_ref text; v_old_private boolean;
  v_prev jsonb; v_cur jsonb; v_state jsonb;
  v_schemas text[]; v_tables text[];
BEGIN
  -- the cap counts other topics of this connection
  IF v_max > 0 AND (SELECT count(*) FROM realtime.subscriptions WHERE conn_id = v_conn AND topic <> v_topic) >= v_max THEN
    RETURN '{"limit":true}';
  END IF;

  -- same keys and hash order as the Go-side topic lock
  PERFORM pg_advisory_xact_lock(h)
  FROM (SELECT DISTINCT hashtextextended(k, 0) AS h FROM unnest(ARRAY['false:' || v_topic, 'true:' || v_topic]) AS k) s ORDER BY h;

  SELECT coalesce(jsonb_agg(to_jsonb(r)), '[]') INTO v_prev FROM (
    SELECT DISTINCT s.topic, s.private, s.gateway_id, s.host, g.url
    FROM realtime.subscriptions s
    JOIN realtime.gateways g ON g.id = s.gateway_id AND g.boot = s.boot AND g.lease_expires > now()
    WHERE s.topic = v_topic AND s.private = v_private) r;

  WITH d AS (DELETE FROM realtime.bindings WHERE conn_id = v_conn AND topic = v_topic RETURNING schema_name, table_name)
  SELECT coalesce(array_agg(schema_name), '{}'), coalesce(array_agg(table_name), '{}') INTO v_schemas, v_tables FROM d;
  DELETE FROM realtime.presence WHERE conn_id = v_conn AND topic = v_topic
  RETURNING jsonb_build_object('key', key, 'phx_ref', phx_ref, 'meta', meta) INTO v_pres;
  DELETE FROM realtime.subscriptions WHERE conn_id = v_conn AND topic = v_topic
  RETURNING join_ref, private INTO v_old_ref, v_old_private;
  IF FOUND THEN
    v_old := jsonb_build_object('join_ref', v_old_ref, 'private', v_old_private, 'presence', v_pres);
  END IF;

  INSERT INTO realtime.subscriptions
    (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role, user_id, email, claims, token_exp,
     self, ack, presence_enabled, presence_key, can_read, can_write, can_persist, can_presence_read, can_presence_write, host)
  VALUES (v_conn, v_topic, v_private, p->>'join_ref', p->>'gateway_id', p->>'boot', p->>'vsn', p->>'role',
     NULLIF(p->>'user_id', '')::uuid, NULLIF(p->>'email', ''), coalesce(p->'claims', '{}'), to_timestamp(NULLIF((p->>'token_exp')::bigint, 0)),
     (p->>'self')::boolean, (p->>'ack')::boolean, (p->>'presence_enabled')::boolean, NULLIF(p->>'presence_key', ''),
     (p->>'can_read')::boolean, (p->>'can_write')::boolean, (p->>'can_persist')::boolean,
     (p->>'can_presence_read')::boolean, (p->>'can_presence_write')::boolean, p->>'host');

  INSERT INTO realtime.gateways (id, boot, url, lease_expires)
  VALUES (p->>'gateway_id', p->>'boot', p->>'url', now() + (p->>'lease_ms')::bigint * interval '1 millisecond')
  ON CONFLICT (id) DO UPDATE SET boot = EXCLUDED.boot, url = EXCLUDED.url,
    lease_expires = greatest(realtime.gateways.lease_expires, EXCLUDED.lease_expires)
  WHERE realtime.gateways.boot COLLATE "C" <= EXCLUDED.boot COLLATE "C" OR realtime.gateways.lease_expires < now();

  SELECT coalesce(jsonb_agg(to_jsonb(r)), '[]') INTO v_cur FROM (
    SELECT DISTINCT s.topic, s.private, s.gateway_id, s.host, g.url
    FROM realtime.subscriptions s
    JOIN realtime.gateways g ON g.id = s.gateway_id AND g.boot = s.boot AND g.lease_expires > now()
    WHERE s.topic = v_topic AND s.private = v_private) r;

  -- one ordered gen bump over the new and the replaced bindings
  IF jsonb_array_length(p->'bindings') > 0 OR cardinality(v_schemas) > 0 THEN
    WITH ins AS (
      INSERT INTO realtime.bindings (conn_id, topic, ord, id, event, schema_name, table_name, filter, columns)
      SELECT v_conn, v_topic, (b->>'ord')::smallint, (b->>'id')::int, b->>'event', b->>'schema_name', b->>'table_name',
             NULLIF(b->>'filter', ''),
             CASE WHEN jsonb_typeof(b->'columns') = 'array' THEN ARRAY(SELECT jsonb_array_elements_text(b->'columns')) END
      FROM jsonb_array_elements(p->'bindings') b
      RETURNING schema_name, table_name)
    INSERT INTO realtime.binding_gen (schema_name, table_name)
    SELECT s, t FROM (SELECT schema_name AS s, table_name AS t FROM ins UNION SELECT * FROM unnest(v_schemas, v_tables)) u ORDER BY s, t
    ON CONFLICT (schema_name, table_name) DO UPDATE SET gen = realtime.binding_gen.gen + 1;
  END IF;

  IF (p->>'want_state')::boolean THEN
    SELECT coalesce(jsonb_agg(jsonb_build_object('key', pr.key, 'phx_ref', pr.phx_ref, 'meta', pr.meta) ORDER BY pr.key, pr.updated_at), '[]')
    INTO v_state
    FROM realtime.presence pr
    JOIN realtime.subscriptions s ON s.conn_id = pr.conn_id AND s.topic = pr.topic
    JOIN realtime.gateways g ON g.id = s.gateway_id AND g.boot = s.boot AND g.lease_expires > now()
    WHERE pr.topic = v_topic AND pr.private = v_private AND (s.token_exp IS NULL OR s.token_exp > now());
  END IF;

  RETURN jsonb_build_object('prev', v_prev, 'cur', v_cur, 'old', v_old, 'state', v_state);
END $$;`

// PresenceMaxCalls is the track/untrack budget per 30s window before a socket is closed.
const PresenceMaxCalls = 5

var maxCallsSQL = strconv.Itoa(PresenceMaxCalls)

const presenceRateWindow = `CASE WHEN presence_window > now() - interval '30 seconds' THEN presence_window ELSE now() END`
const presenceRateCalls = `CASE WHEN presence_window > now() - interval '30 seconds' THEN presence_calls + 1 ELSE 1 END`

// presenceResult builds the _presence result; %[1]s is the CTE holding the tracked key, %[2]s the one holding the previous entry.
const presenceResult = `r AS (
  SELECT s.conn_id, s.join_ref, s.gateway_id, s.host, g.url
  FROM realtime.subscriptions s JOIN realtime.gateways g ON g.id = s.gateway_id AND g.boot = s.boot AND g.lease_expires > now()
  WHERE s.topic = v_topic AND s.private = v_private AND s.can_presence_read
    AND (s.token_exp IS NULL OR s.token_exp > now()) AND (s.presence_enabled OR s.conn_id = v_conn))
SELECT jsonb_build_object('calls', (SELECT presence_calls FROM rl), 'key', (SELECT key FROM %[1]s),
  'old_ref', (SELECT phx_ref FROM %[2]s), 'old_meta', (SELECT meta FROM %[2]s),
  'was_enabled', (SELECT presence_enabled FROM cur),
  'tracker_in_targets', EXISTS (SELECT 1 FROM r WHERE conn_id = v_conn),
  'to', (SELECT coalesce(jsonb_agg(to_jsonb(r)), '[]') FROM r))
INTO v_out;`

// realtimePresenceFunction tracks or untracks under the topic locks; the CTEs are one statement so the rate count and the entry change atomically.
var realtimePresenceFunction = `CREATE OR REPLACE FUNCTION realtime._presence(p jsonb) RETURNS jsonb
LANGUAGE plpgsql SET search_path = pg_catalog AS $$
DECLARE
  v_conn text := p->>'conn_id';
  v_topic text := p->>'topic';
  v_private boolean; v_join_ref text; v_gateway text;
  v_out jsonb; v_state jsonb;
BEGIN
  -- same keys and hash order as the Go-side topic lock
  PERFORM pg_advisory_xact_lock(h)
  FROM (SELECT DISTINCT hashtextextended(k, 0) AS h FROM unnest(ARRAY['false:' || v_topic, 'true:' || v_topic]) AS k) s ORDER BY h;

  SELECT private, join_ref, gateway_id INTO v_private, v_join_ref, v_gateway
  FROM realtime.subscriptions WHERE conn_id = v_conn AND topic = v_topic;
  IF NOT FOUND OR v_join_ref IS DISTINCT FROM coalesce(p->>'join_ref', '') THEN
    RETURN '{"matched":false}';
  END IF;

  IF p->>'op' = 'track' THEN
    WITH rl AS (
      UPDATE realtime.subscriptions SET presence_enabled = presence_enabled OR (` + presenceRateCalls + `) <= ` + maxCallsSQL + `,
        presence_calls = ` + presenceRateCalls + `, presence_window = ` + presenceRateWindow + `
      WHERE conn_id = v_conn AND topic = v_topic AND can_presence_write AND (token_exp IS NULL OR token_exp > now())
      RETURNING presence_calls, presence_key),
    cur AS (SELECT presence_enabled FROM realtime.subscriptions WHERE conn_id = v_conn AND topic = v_topic),
    old AS (SELECT phx_ref, meta FROM realtime.presence WHERE conn_id = v_conn AND topic = v_topic),
    up AS (
      INSERT INTO realtime.presence (conn_id, topic, private, key, phx_ref, meta)
      SELECT v_conn, v_topic, v_private, COALESCE(rl.presence_key, gen_random_uuid()::text), p->>'phx_ref', p->'meta' FROM rl WHERE rl.presence_calls <= ` + maxCallsSQL + `
      ON CONFLICT (conn_id, topic) DO UPDATE SET phx_ref = EXCLUDED.phx_ref, meta = EXCLUDED.meta, updated_at = now()
      RETURNING key),
    ` + fmt.Sprintf(presenceResult, "up", "old") + `
  ELSE
    WITH rl AS (
      UPDATE realtime.subscriptions SET
        presence_calls = ` + presenceRateCalls + `, presence_window = ` + presenceRateWindow + `
      WHERE conn_id = v_conn AND topic = v_topic AND can_presence_write AND (token_exp IS NULL OR token_exp > now())
      RETURNING presence_calls),
    cur AS (SELECT presence_enabled FROM realtime.subscriptions WHERE conn_id = v_conn AND topic = v_topic),
    d AS (
      DELETE FROM realtime.presence WHERE conn_id = v_conn AND topic = v_topic AND EXISTS (SELECT 1 FROM rl WHERE presence_calls <= ` + maxCallsSQL + `)
      RETURNING key, phx_ref, meta),
    ` + fmt.Sprintf(presenceResult, "d", "d") + `
  END IF;

  IF (p->>'want_state')::boolean AND coalesce((v_out->>'calls')::int, 0) BETWEEN 1 AND ` + maxCallsSQL + `
     AND NOT coalesce((v_out->>'was_enabled')::boolean, true) AND (v_out->>'tracker_in_targets')::boolean THEN
    SELECT coalesce(jsonb_agg(jsonb_build_object('key', pr.key, 'phx_ref', pr.phx_ref, 'meta', pr.meta) ORDER BY pr.key, pr.updated_at), '[]')
    INTO v_state
    FROM realtime.presence pr
    JOIN realtime.subscriptions s ON s.conn_id = pr.conn_id AND s.topic = pr.topic
    JOIN realtime.gateways g ON g.id = s.gateway_id AND g.boot = s.boot AND g.lease_expires > now()
    WHERE pr.topic = v_topic AND pr.private = v_private AND (s.token_exp IS NULL OR s.token_exp > now());
  END IF;

  RETURN v_out || jsonb_build_object('matched', true, 'gateway_id', v_gateway, 'private', v_private, 'state', v_state);
END $$;`

// generateRealtimeFunctionGrants limits the SECURITY DEFINER helpers; call after generateRealtimeFunctions.
func generateRealtimeFunctionGrants(roles domain.Roles) []string {
	apiRoles := apiRoleList(roles)
	return []string{
		`REVOKE ALL ON FUNCTION realtime.maintain() FROM PUBLIC;`,
		fmt.Sprintf(`GRANT EXECUTE ON FUNCTION realtime.maintain() TO %s;`, roles.Service),
		`REVOKE ALL ON FUNCTION realtime._ensure_partition(timestamp), realtime._probe(text, text[]), realtime._send(jsonb, bytea, text, text, boolean) FROM PUBLIC;`,
		fmt.Sprintf(`GRANT EXECUTE ON FUNCTION realtime._ensure_partition(timestamp), realtime._probe(text, text[]), realtime._send(jsonb, bytea, text, text, boolean) TO %s;`, apiRoles),
		fmt.Sprintf(`GRANT EXECUTE ON FUNCTION realtime.topic(), realtime.authorize(text, text[], text[]) TO %s;`, apiRoles),
		`REVOKE ALL ON FUNCTION realtime._join(jsonb), realtime._presence(jsonb) FROM PUBLIC;`,
		fmt.Sprintf(`GRANT EXECUTE ON FUNCTION realtime._join(jsonb), realtime._presence(jsonb) TO %s;`, roles.Service),
		`REVOKE ALL ON FUNCTION realtime._subscribed(text, text), realtime._ensure_buffer(), realtime.capture(), realtime.capture_update(), realtime.capture_prime(), realtime.capture_messages(), realtime.drain(), realtime.drain_gens() FROM PUBLIC;`,
		fmt.Sprintf(`GRANT EXECUTE ON FUNCTION realtime.drain(), realtime.drain_gens() TO %s;`, apiRoles),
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
	ddl = append(ddl, generateRealtimeFunctions(roles)...)
	ddl = append(ddl, generateRealtimeCaptureFunctions()...)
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

const realtimeCaptureOn = `current_setting('realtime.capture', true) IS NOT DISTINCT FROM 'on'`

var realtimeTriggerNames = []string{"inz_rt_ins", "inz_rt_upd_pre", "inz_rt_upd", "inz_rt_del"}

// generateRealtimeCaptureFunctions emits the capture, buffer and drain functions the per-table triggers call.
func generateRealtimeCaptureFunctions() []string {
	return []string{
		`CREATE OR REPLACE FUNCTION realtime._subscribed(p_schema text, p_table text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE k text := 'realtime.t_' || md5('"' || replace(p_schema, '"', '""') || '"."' || replace(p_table, '"', '""') || '"'); v text := current_setting(k, true);
BEGIN
  IF v IS NULL OR v = '' THEN
    v := CASE WHEN EXISTS (SELECT 1 FROM realtime.bindings
                           WHERE schema_name IN (p_schema, '*') AND table_name IN (p_table, '*'))
              THEN 'y' ELSE 'n' END;
    PERFORM set_config(k, v, true);
  END IF;
  RETURN v = 'y';
END $$;`,

		`CREATE OR REPLACE FUNCTION realtime._ensure_buffer() RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE r regclass := to_regclass('pg_temp.inz_rt_changes');
BEGIN
  IF r IS NULL THEN
    CREATE TEMP TABLE inz_rt_changes (
      seq bigint GENERATED ALWAYS AS IDENTITY, kind "char" NOT NULL,
      schema_name text, table_name text, new jsonb, old jsonb
    ) ON COMMIT DELETE ROWS;
  ELSIF (SELECT relowner FROM pg_class WHERE oid = r) <> (SELECT oid FROM pg_roles WHERE rolname = current_user) THEN
    RAISE EXCEPTION 'realtime change buffer is not owned by the engine' USING ERRCODE = '42501';
  END IF;
END $$;`,

		`CREATE OR REPLACE FUNCTION realtime.capture() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
  cap  bigint := coalesce(nullif(current_setting('realtime.max_changes', true), '')::bigint, 1000);
  have bigint := coalesce(nullif(current_setting('realtime.captured_n', true), '')::bigint, 0);
  n    bigint;
  mk   text := 'realtime.m_' || md5('"' || replace(TG_TABLE_SCHEMA, '"', '""') || '"."' || replace(TG_TABLE_NAME, '"', '""') || '"');
BEGIN
  IF current_setting('realtime.over', true) = 'on' THEN
    IF current_setting(mk, true) IS DISTINCT FROM 'y' AND realtime._subscribed(TG_TABLE_SCHEMA, TG_TABLE_NAME) THEN
      INSERT INTO pg_temp.inz_rt_changes (kind, schema_name, table_name) VALUES ('X', TG_TABLE_SCHEMA, TG_TABLE_NAME);
      PERFORM set_config(mk, 'y', true);
    END IF;
    RETURN NULL;
  END IF;
  IF NOT realtime._subscribed(TG_TABLE_SCHEMA, TG_TABLE_NAME) THEN RETURN NULL; END IF;
  PERFORM realtime._ensure_buffer();
  IF TG_OP = 'INSERT' THEN
    INSERT INTO pg_temp.inz_rt_changes (kind, schema_name, table_name, new)
      SELECT 'I', TG_TABLE_SCHEMA, TG_TABLE_NAME, to_jsonb(x) FROM inz_new x LIMIT cap - have + 1;
  ELSE
    INSERT INTO pg_temp.inz_rt_changes (kind, schema_name, table_name, old)
      SELECT 'D', TG_TABLE_SCHEMA, TG_TABLE_NAME, to_jsonb(x) FROM inz_old x LIMIT cap - have + 1;
  END IF;
  GET DIAGNOSTICS n = ROW_COUNT;
  IF n > 0 THEN
    PERFORM set_config('realtime.captured_n', (have + n)::text, true);
    PERFORM set_config('realtime.captured', 'on', true);
    IF have + n > cap THEN
      PERFORM set_config('realtime.over', 'on', true);
      PERFORM set_config(mk, 'y', true);
    END IF;
  END IF;
  RETURN NULL;
END $$;`,

		`CREATE OR REPLACE FUNCTION realtime.capture_update() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
  cap  bigint;
  have bigint;
BEGIN
  IF current_setting('realtime.over', true) = 'on' THEN
    IF current_setting(TG_ARGV[1], true) IS DISTINCT FROM 'y' AND realtime._subscribed(TG_TABLE_SCHEMA, TG_TABLE_NAME) THEN
      INSERT INTO pg_temp.inz_rt_changes (kind, schema_name, table_name) VALUES ('X', TG_TABLE_SCHEMA, TG_TABLE_NAME);
      PERFORM set_config(TG_ARGV[1], 'y', true);
    END IF;
    RETURN NULL;
  END IF;
  IF current_setting(TG_ARGV[0], true) IS DISTINCT FROM 'y'
     AND NOT realtime._subscribed(TG_TABLE_SCHEMA, TG_TABLE_NAME) THEN RETURN NULL; END IF;
  cap  := coalesce(nullif(current_setting('realtime.max_changes', true), '')::bigint, 1000);
  have := coalesce(nullif(current_setting('realtime.captured_n', true), '')::bigint, 0);
  IF have = 0 THEN
    PERFORM realtime._ensure_buffer();
    PERFORM set_config('realtime.captured', 'on', true);
  END IF;
  INSERT INTO pg_temp.inz_rt_changes (kind, schema_name, table_name, new, old)
  VALUES ('U', TG_TABLE_SCHEMA, TG_TABLE_NAME, to_jsonb(NEW), to_jsonb(OLD));
  PERFORM set_config('realtime.captured_n', (have + 1)::text, true);
  IF have + 1 > cap THEN
    PERFORM set_config('realtime.over', 'on', true);
    PERFORM set_config(TG_ARGV[1], 'y', true);
  END IF;
  RETURN NULL;
END $$;`,

		`CREATE OR REPLACE FUNCTION realtime.capture_prime() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
  PERFORM realtime._subscribed(TG_TABLE_SCHEMA, TG_TABLE_NAME);
  RETURN NULL;
END $$;`,

		`CREATE OR REPLACE FUNCTION realtime.capture_messages() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
  cap  bigint := coalesce(nullif(current_setting('realtime.max_changes', true), '')::bigint, 1000);
  have bigint := coalesce(nullif(current_setting('realtime.captured_n', true), '')::bigint, 0);
  n    bigint;
BEGIN
  IF current_setting('realtime.over', true) = 'on' THEN RETURN NULL; END IF;
  PERFORM realtime._ensure_buffer();
  INSERT INTO pg_temp.inz_rt_changes (kind, schema_name, table_name, new)
    SELECT 'B', 'realtime', 'messages', jsonb_build_object(
      'id', m.id, 'topic', m.topic, 'event', m.event, 'private', coalesce(m.private, false),
      'payload', m.payload, 'binary_payload', replace(encode(m.binary_payload, 'base64'), E'\n', ''))
    FROM inz_new m WHERE NOT m.skip_broadcast AND m.extension = 'broadcast'
    LIMIT cap - have + 1;
  GET DIAGNOSTICS n = ROW_COUNT;
  IF n > 0 THEN
    PERFORM set_config('realtime.captured_n', (have + n)::text, true);
    PERFORM set_config('realtime.captured', 'on', true);
    IF have + n > cap THEN PERFORM set_config('realtime.over', 'on', true); END IF;
  END IF;
  RETURN NULL;
END $$;`,

		fmt.Sprintf(`DO $$ BEGIN
IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = 'realtime.messages'::regclass AND tgname = 'inz_rt_msg') THEN
  CREATE TRIGGER inz_rt_msg AFTER INSERT ON realtime.messages
    REFERENCING NEW TABLE AS inz_new FOR EACH STATEMENT
    WHEN (%s)
    EXECUTE FUNCTION realtime.capture_messages();
END IF;
END $$;`, realtimeCaptureOn),

		`CREATE OR REPLACE FUNCTION realtime.drain()
RETURNS TABLE (seq bigint, kind "char", schema_name text, table_name text, new jsonb, old jsonb, total int, ts timestamptz)
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
  IF current_setting('realtime.captured', true) IS DISTINCT FROM 'on' THEN RETURN; END IF;
  RETURN QUERY SELECT c.seq, c.kind, c.schema_name, c.table_name, c.new, c.old,
                      least(current_setting('realtime.captured_n')::bigint, 2147483647)::int, clock_timestamp()
               FROM pg_temp.inz_rt_changes c ORDER BY c.seq;
END $$;`,

		`CREATE OR REPLACE FUNCTION realtime.drain_gens()
RETURNS TABLE (schema_name text, table_name text, gen bigint)
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
  IF current_setting('realtime.captured', true) IS DISTINCT FROM 'on' THEN RETURN; END IF;
  RETURN QUERY SELECT g.schema_name, g.table_name, g.gen FROM realtime.binding_gen g
               WHERE EXISTS (SELECT 1 FROM pg_temp.inz_rt_changes c
                             WHERE g.schema_name IN (c.schema_name, '*') AND g.table_name IN (c.table_name, '*'));
END $$;`,
	}
}

// realtimeCacheKey must match the md5 expression in realtime._subscribed.
func realtimeCacheKey(schema, table string) string {
	quote := func(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
	return fmt.Sprintf("%x", md5.Sum([]byte(quote(schema)+"."+quote(table))))
}

// generateRealtimeTriggers emits the capture triggers for a realtime table.
func generateRealtimeTriggers(name string, t domain.Table) []string {
	if !t.RealtimeEnabled() {
		return nil
	}
	tbl := qualifiedTableName(name, t)
	cacheKey := "realtime.t_" + realtimeCacheKey(t.EffectiveSchema(), name)
	markerKey := "realtime.m_" + realtimeCacheKey(t.EffectiveSchema(), name)
	return []string{
		fmt.Sprintf("CREATE OR REPLACE TRIGGER inz_rt_ins AFTER INSERT ON %s\n  REFERENCING NEW TABLE AS inz_new FOR EACH STATEMENT\n  WHEN (%s)\n  EXECUTE FUNCTION realtime.capture();", tbl, realtimeCaptureOn),
		fmt.Sprintf("CREATE OR REPLACE TRIGGER inz_rt_upd_pre BEFORE UPDATE ON %s\n  FOR EACH STATEMENT\n  WHEN (%s)\n  EXECUTE FUNCTION realtime.capture_prime();", tbl, realtimeCaptureOn),
		fmt.Sprintf("CREATE OR REPLACE TRIGGER inz_rt_upd AFTER UPDATE ON %[1]s\n  FOR EACH ROW\n  WHEN (%[2]s AND current_setting('%[3]s', true) IS DISTINCT FROM 'n')\n  EXECUTE FUNCTION realtime.capture_update('%[3]s', '%[4]s');", tbl, realtimeCaptureOn, cacheKey, markerKey),
		fmt.Sprintf("CREATE OR REPLACE TRIGGER inz_rt_del AFTER DELETE ON %s\n  REFERENCING OLD TABLE AS inz_old FOR EACH STATEMENT\n  WHEN (%s)\n  EXECUTE FUNCTION realtime.capture();", tbl, realtimeCaptureOn),
	}
}

// diffRemovedRealtimeTriggers drops capture triggers on tables that stay but stop being realtime.
func diffRemovedRealtimeTriggers(old, new *domain.Config) []string {
	var ddl []string
	for _, name := range sortedKeys(old.Tables) {
		oldTable := old.Tables[name]
		newTable, kept := new.Tables[name]
		if !oldTable.RealtimeEnabled() || !kept || newTable.RealtimeEnabled() {
			continue
		}
		for _, trg := range realtimeTriggerNames {
			ddl = append(ddl, fmt.Sprintf("DROP TRIGGER IF EXISTS %s ON %s;", trg, qualifiedTableName(name, oldTable)))
		}
	}
	return ddl
}
