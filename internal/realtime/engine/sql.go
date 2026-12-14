package engine

const (
	sqlLockTopics = `SELECT pg_advisory_xact_lock(h) FROM (SELECT DISTINCT hashtextextended(k, 0) AS h FROM unnest($1::text[]) AS k) s ORDER BY h`

	sqlCountOthers = `SELECT count(*)::int AS n FROM realtime.subscriptions WHERE conn_id = $1 AND topic <> $2`

	sqlConnTopics = `SELECT topic, private FROM realtime.subscriptions WHERE conn_id = $1`

	sqlConnsTopics = `SELECT conn_id, topic, private FROM realtime.subscriptions WHERE conn_id = ANY($1::text[])`

	sqlGetSub = `SELECT conn_id, topic, private, join_ref, gateway_id, boot, host, vsn, role,
  COALESCE(user_id::text, '') AS user_id, COALESCE(email, '') AS email, claims::text AS claims,
  extract(epoch FROM token_exp)::bigint AS token_exp, self, ack, presence_enabled, can_write, can_persist
FROM realtime.subscriptions WHERE conn_id = $1 AND topic = $2`

	sqlInsertSub = `INSERT INTO realtime.subscriptions
  (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role, user_id, email, claims, token_exp,
   self, ack, presence_enabled, presence_key, can_read, can_write, can_persist, can_presence_read, can_presence_write, host)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, '')::uuid, NULLIF($10, ''), $11::jsonb, to_timestamp(NULLIF($12::bigint, 0)),
   $13, $14, $15, NULLIF($16, ''), $17, $18, $19, $20, $21, $22)`

	sqlUpdateIdentity = `UPDATE realtime.subscriptions SET role = $3, user_id = NULLIF($4, '')::uuid, email = NULLIF($5, ''),
  claims = $6::jsonb, token_exp = to_timestamp(NULLIF($7::bigint, 0)),
  can_read = $8, can_write = $9, can_persist = $10, can_presence_read = $11, can_presence_write = $12
WHERE conn_id = $1 AND topic = $2 AND join_ref = $13`

	// ponytail: a clock stepping back across a restart is ignored until the old lease expires (60 s), then self-heals.
	sqlUpsertGateway = `INSERT INTO realtime.gateways (id, boot, url, lease_expires)
VALUES ($1, $2, $3, now() + interval '60 seconds')
ON CONFLICT (id) DO UPDATE SET boot = EXCLUDED.boot, url = EXCLUDED.url,
  lease_expires = greatest(realtime.gateways.lease_expires, EXCLUDED.lease_expires)
WHERE realtime.gateways.boot COLLATE "C" <= EXCLUDED.boot COLLATE "C" OR realtime.gateways.lease_expires < now()`

	sqlExpireGateways = `DELETE FROM realtime.gateways WHERE lease_expires < now() - interval '10 minutes' RETURNING id`

	sqlMaintain = `SELECT realtime.maintain()`

	// $1,$2: optional (conn, topic) filter; $3: gateway id filter, '' for any.
	sqlDeadRows = `SELECT s.conn_id, s.topic, s.private FROM realtime.subscriptions s
LEFT JOIN realtime.gateways g ON g.id = s.gateway_id AND g.boot = s.boot AND g.lease_expires > now()
WHERE g.id IS NULL AND ($3 = '' OR s.gateway_id = $3)
  AND (cardinality($1::text[]) = 0 OR (s.conn_id, s.topic) IN (SELECT * FROM unnest($1::text[], $2::text[])))
ORDER BY s.topic, s.conn_id LIMIT 5000`

	// $3,$4: gateway id and boot; $5,$6: the (conn, topic) pairs the gateway reports for host $7.
	sqlUnreportedRows = `SELECT s.conn_id, s.topic, s.private FROM realtime.subscriptions s
WHERE s.gateway_id = $3 AND s.boot = $4 AND s.host = $7 AND s.joined_at < now() - interval '35 seconds'
  AND NOT EXISTS (SELECT 1 FROM unnest($5::text[], $6::text[]) r(c, t) WHERE r.c = s.conn_id AND r.t = s.topic)
  AND (cardinality($1::text[]) = 0 OR (s.conn_id, s.topic) IN (SELECT * FROM unnest($1::text[], $2::text[])))
ORDER BY s.topic, s.conn_id LIMIT 5000`

	sqlMissingRows = `SELECT r.c AS conn_id, r.t AS topic, r.j AS join_ref FROM unnest($3::text[], $4::text[], $5::text[]) r(c, t, j)
LEFT JOIN realtime.subscriptions s ON s.conn_id = r.c AND s.topic = r.t AND s.join_ref = r.j AND s.gateway_id = $1 AND s.boot = $2
WHERE s.conn_id IS NULL`

	sqlGatewayTopics = `SELECT DISTINCT topic, private FROM realtime.subscriptions WHERE gateway_id = $1 AND boot = $2 AND host = $3`

	sqlDeleteBindings = `DELETE FROM realtime.bindings WHERE (conn_id, topic) IN (SELECT * FROM unnest($1::text[], $2::text[]))
RETURNING schema_name, table_name`

	// $1,$2: (schema, table) pairs; one ordered upsert so concurrent txs lock gen rows in the same order.
	sqlBumpGens = `INSERT INTO realtime.binding_gen (schema_name, table_name)
SELECT s, t FROM (SELECT DISTINCT * FROM unnest($1::text[], $2::text[]) u(s, t)) d ORDER BY s, t
ON CONFLICT (schema_name, table_name) DO UPDATE SET gen = realtime.binding_gen.gen + 1`

	sqlBumpChannelGens = `INSERT INTO realtime.binding_gen (schema_name, table_name)
SELECT DISTINCT schema_name, table_name FROM realtime.bindings WHERE conn_id = $1 AND topic = $2 ORDER BY schema_name, table_name
ON CONFLICT (schema_name, table_name) DO UPDATE SET gen = realtime.binding_gen.gen + 1`

	sqlDeletePresence = `DELETE FROM realtime.presence WHERE (conn_id, topic) IN (SELECT * FROM unnest($1::text[], $2::text[]))
RETURNING conn_id, topic, key, phx_ref, meta::text AS meta`

	sqlDeleteSubs = `DELETE FROM realtime.subscriptions WHERE (conn_id, topic) IN (SELECT * FROM unnest($1::text[], $2::text[]))
RETURNING conn_id, topic, private, join_ref`

	sqlRecipientGateways = `SELECT s.conn_id, s.topic, s.gateway_id, s.host, g.url FROM realtime.subscriptions s
JOIN realtime.gateways g ON g.id = s.gateway_id AND g.boot = s.boot AND g.lease_expires > now()
WHERE (s.conn_id, s.topic) IN (SELECT * FROM unnest($1::text[], $2::text[]))`

	sqlLiveGateways = `SELECT DISTINCT s.topic, s.private, s.gateway_id, s.host, g.url
FROM realtime.subscriptions s
JOIN realtime.gateways g ON g.id = s.gateway_id AND g.boot = s.boot AND g.lease_expires > now()
WHERE (s.topic, s.private) IN (SELECT * FROM unnest($1::text[], $2::boolean[]))`

	sqlAuthorize = `SELECT read_ok, write_ok FROM realtime.authorize($1, $2::text[], $3::text[])`
)
