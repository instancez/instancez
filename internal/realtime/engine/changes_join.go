package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"strings"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

const maxBindingsPerChannel = 100

const sqlInsertBindings = `WITH ins AS (
  INSERT INTO realtime.bindings (conn_id, topic, ord, id, event, schema_name, table_name, filter, columns)
  SELECT $1, $2, (b->>'ord')::smallint, (b->>'id')::int, b->>'event', b->>'schema_name', b->>'table_name',
         NULLIF(b->>'filter', ''),
         CASE WHEN jsonb_typeof(b->'columns') = 'array' THEN ARRAY(SELECT jsonb_array_elements_text(b->'columns')) END
  FROM jsonb_array_elements($3::jsonb) b
  RETURNING schema_name, table_name)
INSERT INTO realtime.binding_gen (schema_name, table_name)
SELECT s, t FROM (SELECT schema_name AS s, table_name AS t FROM ins UNION SELECT * FROM unnest($4::text[], $5::text[])) u ORDER BY s, t
ON CONFLICT (schema_name, table_name) DO UPDATE SET gen = realtime.binding_gen.gen + 1`

// RegisterChanges installs the postgres_changes join hook.
func RegisterChanges(e *Engine) { e.OnJoin(e.joinChanges) }

// BindingID is stable per binding and always in 1..2^27-1, so clients can test it for truthiness.
func BindingID(event, schema, table, filter string, sel []string) int {
	b, _ := json.Marshal(struct {
		Event  string   `json:"event"`
		Schema string   `json:"schema"`
		Table  string   `json:"table"`
		Filter string   `json:"filter"`
		Select []string `json:"select"`
	}{event, schema, table, filter, sel})
	h := fnv.New32a()
	_, _ = h.Write(b)
	return int(h.Sum32()%(1<<27-1)) + 1
}

type bindingIn struct {
	Event  string   `json:"event"`
	Schema *string  `json:"schema"`
	Table  *string  `json:"table"`
	Filter *string  `json:"filter"`
	Select []string `json:"select"`
}

type bindingRow struct {
	Ord        int      `json:"ord"`
	ID         int      `json:"id"`
	Event      string   `json:"event"`
	SchemaName string   `json:"schema_name"`
	TableName  string   `json:"table_name"`
	Filter     string   `json:"filter"`
	Columns    []string `json:"columns"`
}

func (b bindingIn) echo(id int) map[string]any {
	m := map[string]any{"id": id, "event": b.Event}
	for k, v := range map[string]*string{"schema": b.Schema, "table": b.Table, "filter": b.Filter} {
		if v != nil {
			m[k] = *v
		}
	}
	if b.Select != nil {
		m["select"] = b.Select
	}
	return m
}

func (e *Engine) joinChanges(ctx context.Context, tx domain.Tx, j *Join) error {
	raw := j.Cfg.PostgresChanges
	if len(raw) == 0 {
		return nil
	}
	echo, rows, msg := e.validateBindings(raw)
	if msg != "" {
		if j.Cfg.PostgresChangesOptions.Wait {
			j.Fail = &JoinFail{Reason: "RealtimeDisabledForConfiguration: " + msg}
			return nil
		}
		if echo != nil {
			j.Reply["postgres_changes"] = echo
		}
		j.After = append(j.After, postgresSystem(j.Sub, "error", msg))
		return nil
	}
	body, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, sqlInsertBindings, j.Sub.Conn, j.Sub.Topic, string(body), j.staleSchemas, j.staleTables); err != nil {
		return err
	}
	j.staleSchemas, j.staleTables = nil, nil
	j.Reply["postgres_changes"] = echo
	j.After = append(j.After, postgresSystem(j.Sub, "ok", "Subscribed to PostgreSQL"))
	return nil
}

func postgresSystem(s Sub, status, message string) realtime.Outbound {
	return realtime.Outbound{Event: "system", Data: mustJSON(map[string]any{
		"extension": "postgres_changes", "status": status, "message": message, "channel": s.SubTopic,
	})}
}

// validateBindings is all-or-nothing; echo is nil when any entry cannot be decoded.
func (e *Engine) validateBindings(raw []json.RawMessage) (echo []map[string]any, rows []bindingRow, msg string) {
	if len(raw) > maxBindingsPerChannel {
		return nil, nil, fmt.Sprintf("Too many postgres_changes bindings, maximum %d", maxBindingsPerChannel)
	}
	var cfg *domain.Config
	if e.d.Config != nil {
		cfg = e.d.Config()
	}
	for i, r := range raw {
		var b bindingIn
		if err := json.Unmarshal(r, &b); err != nil || string(r) == "null" {
			return nil, nil, "Error parsing `postgres_changes` params: " + truncate(string(r), 256)
		}
		schema, table := deref(b.Schema), deref(b.Table)
		if b.Table == nil || table == "" {
			table = "*"
		}
		if len(b.Select) == 0 {
			b.Select = nil
		}
		filter := deref(b.Filter)
		id := BindingID(b.Event, schema, table, filter, b.Select)
		echo = append(echo, b.echo(id))
		rows = append(rows, bindingRow{Ord: i, ID: id, Event: b.Event, SchemaName: schema, TableName: table, Filter: filter, Columns: b.Select})
		if msg == "" {
			msg = checkBinding(cfg, b, schema, table, filter)
		}
	}
	if msg != "" {
		rows = nil
	}
	return echo, rows, msg
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}

func checkBinding(cfg *domain.Config, b bindingIn, schema, table, filter string) string {
	switch b.Event {
	case "*", "INSERT", "UPDATE", "DELETE":
	default:
		return "Error parsing `event` params: " + b.Event
	}
	tables := matchTables(cfg, schema, table)
	if table != "*" && len(tables) == 0 || table == "*" && (schema == "" || reservedSchema(schema)) {
		return unableToSubscribe(b, schema, table)
	}
	var resolve domain.FieldResolver
	if cfg != nil {
		resolve = domain.ResolverOver(cfg.Tables)
	}
	colType := func(col string) (string, bool) {
		var typ string
		for i, t := range tables {
			f, ok := t.GetField(col)
			if !ok {
				return "", false
			}
			ft := typnameOf(domain.EffectiveType(f, resolve))
			if i > 0 && ft != typ {
				return "", false
			}
			typ = ft
		}
		return typ, len(tables) > 0
	}
	if _, err := ParseFilter(filter, colType); err != nil {
		return err.Error()
	}
	for _, c := range b.Select {
		if _, ok := colType(c); !ok {
			return "invalid column for select " + c
		}
	}
	return ""
}

func unableToSubscribe(b bindingIn, schema, table string) string {
	filters, sel := "[]", "nil"
	if f := deref(b.Filter); f != "" {
		filters = "[" + f + "]"
	}
	if b.Select != nil {
		sel = "[" + strings.Join(b.Select, ", ") + "]"
	}
	return fmt.Sprintf("Unable to subscribe to changes with given parameters. Please check Realtime is enabled for the given connect parameters: [event: %s, schema: %s, table: %s, filters: %s, select: %s]",
		b.Event, schema, table, filters, sel)
}

func reservedSchema(s string) bool {
	return s == "auth" || s == "storage" || s == "realtime" || s == "information_schema" || strings.HasPrefix(s, "pg_")
}

// matchTables returns realtime-enabled config tables matching the binding scope, in name order.
func matchTables(cfg *domain.Config, schema, table string) []domain.Table {
	if cfg == nil {
		return nil
	}
	var out []domain.Table
	for _, name := range slices.Sorted(maps.Keys(cfg.Tables)) {
		t := cfg.Tables[name]
		s := t.EffectiveSchema()
		if !t.RealtimeEnabled() || reservedSchema(s) || schema != "*" && s != schema || table != "*" && name != table {
			continue
		}
		out = append(out, t)
	}
	return out
}

// typnameOf maps a config SQL type to its pg_type.typname.
func typnameOf(sqlType string) string {
	t := strings.ToLower(strings.TrimSpace(sqlType))
	if base, ok := strings.CutSuffix(t, "[]"); ok {
		return "_" + typnameOf(base)
	}
	if i := strings.IndexByte(t, '('); i >= 0 {
		t = strings.TrimSpace(t[:i])
	}
	switch t {
	case "bigint", "bigserial":
		return "int8"
	case "integer", "int", "serial":
		return "int4"
	case "smallint", "smallserial":
		return "int2"
	case "boolean":
		return "bool"
	case "timestamp with time zone":
		return "timestamptz"
	case "timestamp without time zone":
		return "timestamp"
	case "double precision", "double", "float":
		return "float8"
	case "real":
		return "float4"
	case "decimal":
		return "numeric"
	case "character varying":
		return "varchar"
	case "character", "char":
		return "bpchar"
	}
	return t
}
