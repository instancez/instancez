package engine

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

func bindingsCfg() *domain.Config {
	rt := &domain.TableRealtime{}
	return &domain.Config{Version: 1, Tables: map[string]domain.Table{
		"todos": {Realtime: rt, Fields: []domain.Field{
			{Name: "id", Type: "bigserial", PrimaryKey: true}, {Name: "room_id", Type: "bigint"},
			{Name: "body", Type: "text"}, {Name: "done", Type: "boolean"},
		}},
		"plain": {Fields: []domain.Field{{Name: "id", Type: "bigserial", PrimaryKey: true}}},
		"items": {Schema: "other", Realtime: rt, Fields: []domain.Field{
			{Name: "id", Type: "uuid", PrimaryKey: true}, {Name: "body", Type: "text"},
		}},
		"todos2": {Schema: "other", Realtime: rt, Fields: []domain.Field{{Name: "id", Type: "bigserial", PrimaryKey: true}}},
		"hidden": {Schema: "auth", Realtime: rt, Fields: []domain.Field{{Name: "id", Type: "bigserial", PrimaryKey: true}}},
	}}
}

type bnd = map[string]any

func ins(event, schema, table string) bnd {
	return bnd{"event": event, "schema": schema, "table": table}
}

func (f *fix) joinBindings(wait bool, bs ...bnd) realtime.Result {
	f.t.Helper()
	f.cfg = bindingsCfg()
	cfg := map[string]any{"postgres_changes": bs}
	if wait {
		cfg["postgres_changes_options"] = map[string]any{"wait": true}
	}
	return f.event(joinEv(testPK, "realtime:room", map[string]any{"config": cfg}))
}

func (f *fix) stored() []map[string]any {
	f.t.Helper()
	var rows []map[string]any
	f.db.mu.Lock()
	defer f.db.mu.Unlock()
	for _, a := range f.insertArgs {
		var r []map[string]any
		if err := json.Unmarshal([]byte(a[2].(string)), &r); err != nil {
			f.t.Fatal(err)
		}
		rows = append(rows, r...)
	}
	return rows
}

func pgSystem(t *testing.T, res realtime.Result) map[string]any {
	t.Helper()
	for _, m := range res.Messages {
		if m.Event == "system" {
			if d := data(t, m); d["extension"] == "postgres_changes" {
				return d
			}
		}
	}
	return nil
}

func TestBindingErrorMessages(t *testing.T) {
	tooMany := make([]bnd, 101)
	for i := range tooMany {
		tooMany[i] = ins("*", "public", "todos")
	}
	cases := []struct {
		name string
		bs   []bnd
		want string
	}{
		{"table not in config", []bnd{ins("INSERT", "public", "nope")},
			"Unable to subscribe to changes with given parameters. Please check Realtime is enabled for the given connect parameters: [event: INSERT, schema: public, table: nope, filters: [], select: nil]"},
		{"table not realtime", []bnd{ins("*", "public", "plain")},
			"Unable to subscribe to changes with given parameters. Please check Realtime is enabled for the given connect parameters: [event: *, schema: public, table: plain, filters: [], select: nil]"},
		{"reserved schema", []bnd{ins("*", "auth", "hidden")},
			"Unable to subscribe to changes with given parameters. Please check Realtime is enabled for the given connect parameters: [event: *, schema: auth, table: hidden, filters: [], select: nil]"},
		{"wrong schema", []bnd{ins("*", "other", "todos")},
			"Unable to subscribe to changes with given parameters. Please check Realtime is enabled for the given connect parameters: [event: *, schema: other, table: todos, filters: [], select: nil]"},
		{"missing schema", []bnd{{"event": "*", "table": "todos"}},
			"Unable to subscribe to changes with given parameters. Please check Realtime is enabled for the given connect parameters: [event: *, schema: , table: todos, filters: [], select: nil]"},
		{"filter shown", []bnd{{"event": "*", "schema": "public", "table": "nope", "filter": "id=eq.1", "select": []string{"a", "b"}}},
			"Unable to subscribe to changes with given parameters. Please check Realtime is enabled for the given connect parameters: [event: *, schema: public, table: nope, filters: [id=eq.1], select: [a, b]]"},
		{"filter syntax", []bnd{{"event": "*", "schema": "public", "table": "todos", "filter": "foo.hey"}},
			"Error parsing `filter` params: [\"foo\", \"hey\"]"},
		{"in without parens", []bnd{{"event": "*", "schema": "public", "table": "todos", "filter": "id=in.1,2"}},
			"`in` filter value must be wrapped by parentheses"},
		{"empty segment", []bnd{{"event": "*", "schema": "public", "table": "todos", "filter": "id=eq.1,,body=eq.a"}},
			"filter must not contain empty segments (check for extra commas)"},
		{"in too many", []bnd{{"event": "*", "schema": "public", "table": "todos", "filter": "id=in.(" + strings.TrimSuffix(strings.Repeat("1,", 101), ",") + ")"}},
			"too many values for `in` filter. Maximum 100"},
		{"unknown filter column", []bnd{{"event": "*", "schema": "public", "table": "todos", "filter": "nope=eq.1"}},
			"invalid column for filter nope"},
		{"bad is value", []bnd{{"event": "*", "schema": "public", "table": "todos", "filter": "done=is.maybe"}},
			"invalid value for is filter: maybe"},
		{"uncastable value", []bnd{{"event": "*", "schema": "public", "table": "todos", "filter": "id=eq.abc"}},
			"Error parsing `filter` params: invalid input for type int8: \"abc\""},
		{"bad event", []bnd{ins("TRUNCATE", "public", "todos")}, "Error parsing `event` params: TRUNCATE"},
		{"empty event", []bnd{ins("", "public", "todos")}, "Error parsing `event` params: "},
		{"unknown select column", []bnd{{"event": "*", "schema": "public", "table": "todos", "select": []string{"id", "zzz"}}},
			"invalid column for select zzz"},
		{"too many bindings", tooMany, "Too many postgres_changes bindings, maximum 100"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFix(t)
			res := f.joinBindings(false, tc.bs...)
			status, resp := replyOf(t, res)
			if status != "ok" {
				t.Fatalf("join must stay ok without wait: %s %v", status, resp)
			}
			sys := pgSystem(t, res)
			if sys == nil || sys["status"] != "error" || sys["message"] != tc.want || sys["channel"] != "room" {
				t.Fatalf("system = %v, want message %q", sys, tc.want)
			}
			if len(f.stored()) != 0 {
				t.Fatal("invalid bindings must store nothing")
			}
			if len(opsOf(res, "set")) != 1 {
				t.Fatal("channel must stay joined")
			}
		})
	}
}

func TestBindingIDStable(t *testing.T) {
	a := BindingID("*", "public", "todos", "id=eq.1", nil)
	if a != BindingID("*", "public", "todos", "id=eq.1", nil) {
		t.Fatal("id must be deterministic")
	}
	for _, other := range []int{
		BindingID("INSERT", "public", "todos", "id=eq.1", nil), BindingID("*", "other", "todos", "id=eq.1", nil),
		BindingID("*", "public", "x", "id=eq.1", nil), BindingID("*", "public", "todos", "id=eq.2", nil),
	} {
		if other == a {
			t.Fatal("distinct bindings collided")
		}
	}
}

func TestBindingIDNeverZero(t *testing.T) {
	const max = 1<<27 - 1
	for i := range 200000 {
		id := BindingID("*", "public", fmt.Sprintf("t%d", i), "", nil)
		if id < 1 || id > max {
			t.Fatalf("id %d out of 1..%d", id, max)
		}
	}
	if id := BindingID("", "", "", "", nil); id < 1 || id > max {
		t.Fatalf("empty binding id %d", id)
	}
}

func TestBindingIDIncludesSelect(t *testing.T) {
	a := BindingID("*", "public", "todos", "", []string{"id"})
	b := BindingID("*", "public", "todos", "", nil)
	c := BindingID("*", "public", "todos", "", []string{"id", "body"})
	if a == b || a == c || b == c {
		t.Fatalf("select must change the id: %d %d %d", a, b, c)
	}
	if BindingID("*", "public", "todos", "", []string{"a,b"}) == BindingID("*", "public", "todos", "", []string{"a", "b"}) {
		t.Fatal("select values must not be joined ambiguously")
	}
}

func TestBindingIDsMatchReplyOrder(t *testing.T) {
	f := newFix(t)
	in := []bnd{
		{"event": "INSERT", "schema": "public", "table": "todos", "filter": "room_id=eq.5"},
		{"event": "*", "schema": "public", "table": "todos", "select": []string{"id", "body"}},
		ins("DELETE", "other", "items"),
	}
	res := f.joinBindings(false, in...)
	status, resp := replyOf(t, res)
	got, _ := resp["postgres_changes"].([]any)
	if status != "ok" || len(got) != 3 {
		t.Fatalf("got %s %v", status, resp)
	}
	for i, g := range got {
		m := g.(map[string]any)
		for _, k := range []string{"event", "schema", "table", "filter"} {
			if fmt.Sprint(m[k]) != fmt.Sprint(in[i][k]) {
				t.Fatalf("binding %d key %s: got %v want %v", i, k, m[k], in[i][k])
			}
		}
		sel, _ := in[i]["select"].([]string)
		var sels []string
		if s, ok := m["select"].([]any); ok {
			for _, x := range s {
				sels = append(sels, x.(string))
			}
		}
		if !slices.Equal(sels, sel) && (len(sels) != 0 || len(sel) != 0) {
			t.Fatalf("binding %d select %v want %v", i, sels, sel)
		}
		want := BindingID(in[i]["event"].(string), in[i]["schema"].(string), in[i]["table"].(string), fmt.Sprint(valOr(in[i]["filter"])), sel)
		if int(m["id"].(float64)) != want || want == 0 {
			t.Fatalf("binding %d id %v want %d", i, m["id"], want)
		}
	}
	if _, has := got[0].(map[string]any)["select"]; has {
		t.Fatal("select echoed when not sent")
	}
	sys := pgSystem(t, res)
	if sys == nil || sys["status"] != "ok" || sys["message"] != "Subscribed to PostgreSQL" || sys["channel"] != "room" {
		t.Fatalf("system = %v", sys)
	}
	rows := f.stored()
	if len(rows) != 3 {
		t.Fatalf("stored %v", rows)
	}
	for i, r := range rows {
		if int(r["ord"].(float64)) != i || int(r["id"].(float64)) != int(got[i].(map[string]any)["id"].(float64)) {
			t.Fatalf("row %d = %v", i, r)
		}
	}
	if cols, _ := rows[1]["columns"].([]any); len(cols) != 2 || rows[0]["columns"] != nil {
		t.Fatalf("columns wrong: %v / %v", rows[0], rows[1])
	}
}

func valOr(v any) any {
	if v == nil {
		return ""
	}
	return v
}

func TestBindingWildcardTableAndSchema(t *testing.T) {
	f := newFix(t)
	res := f.joinBindings(false,
		bnd{"event": "*", "schema": "public"},
		ins("*", "other", "*"),
		ins("*", "*", "*"),
		ins("INSERT", "*", "todos2"),
		bnd{"event": "*", "schema": "other", "table": "todos2", "select": []string{"id"}},
	)
	status, resp := replyOf(t, res)
	if status != "ok" || pgSystem(t, res)["status"] != "ok" {
		t.Fatalf("got %s %v %v", status, resp, pgSystem(t, res))
	}
	rows := f.stored()
	var got [][2]string
	for _, r := range rows {
		got = append(got, [2]string{r["schema_name"].(string), r["table_name"].(string)})
	}
	want := [][2]string{{"public", "*"}, {"other", "*"}, {"*", "*"}, {"*", "todos2"}, {"other", "todos2"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("stored %v want %v", got, want)
	}
	pc := resp["postgres_changes"].([]any)
	if _, has := pc[0].(map[string]any)["table"]; has {
		t.Fatal("absent table must stay absent in the echo")
	}
}

func TestBindingWildcardFilterNeedsColumnOnEveryTable(t *testing.T) {
	f := newFix(t)
	res := f.joinBindings(false, bnd{"event": "*", "schema": "other", "table": "*", "filter": "body=eq.x"})
	if sys := pgSystem(t, res); sys["status"] != "error" || sys["message"] != "invalid column for filter body" {
		t.Fatalf("system = %v", sys)
	}
	f = newFix(t)
	res = f.joinBindings(false, bnd{"event": "*", "schema": "*", "table": "*", "select": []string{"id"}})
	if sys := pgSystem(t, res); sys["status"] != "error" || sys["message"] != "invalid column for select id" {
		t.Fatalf("int8 vs uuid id must be rejected: %v", sys)
	}
	f = newFix(t)
	res = f.joinBindings(false, bnd{"event": "*", "schema": "*", "table": "todos2", "select": []string{"id"}})
	if sys := pgSystem(t, res); sys["status"] != "ok" {
		t.Fatalf("system = %v", sys)
	}
}

func TestBindingsAllOrNothing(t *testing.T) {
	f := newFix(t)
	res := f.joinBindings(false, ins("*", "public", "todos"), ins("*", "public", "plain"), ins("*", "other", "items"))
	if pgSystem(t, res)["status"] != "error" || len(f.stored()) != 0 {
		t.Fatalf("one bad binding must store none: %v", f.stored())
	}
	if f.db.ran(sqlInsertBindings) != 0 {
		t.Fatal("insert ran")
	}
}

func TestBindingsOneStatementForManyBindings(t *testing.T) {
	f := newFix(t)
	bs := make([]bnd, 100)
	for i := range bs {
		bs[i] = bnd{"event": "*", "schema": "public", "table": "todos", "filter": fmt.Sprintf("id=eq.%d", i)}
	}
	res := f.joinBindings(false, bs...)
	if pgSystem(t, res)["status"] != "ok" || f.db.ran(sqlInsertBindings) != 1 || len(f.stored()) != 100 {
		t.Fatalf("ran=%d stored=%d", f.db.ran(sqlInsertBindings), len(f.stored()))
	}
}

func TestBindingsDuplicatesKeepSameID(t *testing.T) {
	f := newFix(t)
	res := f.joinBindings(false, ins("*", "public", "todos"), ins("*", "public", "todos"))
	_, resp := replyOf(t, res)
	pc := resp["postgres_changes"].([]any)
	if pc[0].(map[string]any)["id"] != pc[1].(map[string]any)["id"] || len(f.stored()) != 2 {
		t.Fatalf("got %v stored %d", pc, len(f.stored()))
	}
}

func TestBindingsAbsentOrEmptyIsNoop(t *testing.T) {
	f := newFix(t)
	res := f.event(joinEv(testPK, "realtime:room", map[string]any{"config": map[string]any{}}))
	_, resp := replyOf(t, res)
	if _, has := resp["postgres_changes"]; has || pgSystem(t, res) != nil || f.db.ran(sqlInsertBindings) != 0 {
		t.Fatalf("no bindings must change nothing: %v", resp)
	}
	f = newFix(t)
	res = f.joinBindings(true)
	_, resp = replyOf(t, res)
	if _, has := resp["postgres_changes"]; has || pgSystem(t, res) != nil {
		t.Fatalf("empty list must change nothing: %v", resp)
	}
}

func TestBindingMalformedEntry(t *testing.T) {
	f := newFix(t)
	f.cfg = bindingsCfg()
	res := f.event(joinEv(testPK, "realtime:room", map[string]any{"config": map[string]any{"postgres_changes": []any{"nope", nil, 5}}}))
	status, _ := replyOf(t, res)
	if sys := pgSystem(t, res); status != "ok" || sys["status"] != "error" || len(f.stored()) != 0 {
		t.Fatalf("got %s %v", status, sys)
	}
}

func TestWaitInvalidBindingJoinError(t *testing.T) {
	f := newFix(t)
	res := f.joinBindings(true, ins("*", "public", "plain"))
	status, resp := replyOf(t, res)
	want := "RealtimeDisabledForConfiguration: Unable to subscribe to changes with given parameters. Please check Realtime is enabled for the given connect parameters: [event: *, schema: public, table: plain, filters: [], select: nil]"
	if status != "error" || resp["reason"] != want {
		t.Fatalf("got %s %v", status, resp)
	}
	if slices.Contains(events(res), "phx_close") || len(res.Channels) != 0 || pgSystem(t, res) != nil {
		t.Fatalf("retryable fail must not close or join: %v", events(res))
	}
	if f.db.rollbacks != 1 || len(f.stored()) != 0 {
		t.Fatalf("rollbacks=%d", f.db.rollbacks)
	}
}

func TestWaitValidBindingOk(t *testing.T) {
	f := newFix(t)
	res := f.joinBindings(true, ins("*", "public", "todos"))
	status, resp := replyOf(t, res)
	sys := pgSystem(t, res)
	if status != "ok" || len(resp["postgres_changes"].([]any)) != 1 || sys["status"] != "ok" || len(f.stored()) != 1 {
		t.Fatalf("got %s %v %v", status, resp, sys)
	}
	if got := events(res); got[0] != "phx_reply" || got[1] != "system" {
		t.Fatalf("order %v", got)
	}
}

func TestBindingStoreFailurePropagates(t *testing.T) {
	f := newFix(t)
	f.failExec[sqlInsertBindings] = fmt.Errorf("db down")
	f.cfg = bindingsCfg()
	_, err := f.e.Event(t.Context(), joinEv(testPK, "realtime:room", map[string]any{"config": map[string]any{"postgres_changes": []bnd{ins("*", "public", "todos")}}}))
	if err == nil || f.db.rollbacks != 1 {
		t.Fatalf("err=%v rollbacks=%d", err, f.db.rollbacks)
	}
}

func TestBindingMixedColumnTypesRejected(t *testing.T) {
	f := newFix(t)
	f.cfg = bindingsCfg()
	f.cfg.Tables["notes"] = domain.Table{Schema: "other", Realtime: &domain.TableRealtime{}, Fields: []domain.Field{{Name: "id", Type: "bigint", PrimaryKey: true}}}
	f.cfg.Tables["tags"] = domain.Table{Schema: "other", Realtime: &domain.TableRealtime{}, Fields: []domain.Field{{Name: "id", Type: "text", PrimaryKey: true}}}
	res := f.event(joinEv(testPK, "realtime:room", map[string]any{"config": map[string]any{"postgres_changes": []bnd{
		{"event": "*", "schema": "other", "table": "*", "filter": "id=eq.1"}}}}))
	if sys := pgSystem(t, res); sys["status"] != "error" || sys["message"] != "invalid column for filter id" || len(f.stored()) != 0 {
		t.Fatalf("system = %v", sys)
	}
}

func TestBindingParseErrorTruncated(t *testing.T) {
	f := newFix(t)
	f.cfg = bindingsCfg()
	res := f.event(joinEv(testPK, "realtime:room", map[string]any{"config": map[string]any{"postgres_changes": []any{strings.Repeat("x", 5000)}}}))
	msg, _ := pgSystem(t, res)["message"].(string)
	if len(msg) == 0 || len(msg) > 400 || !strings.HasSuffix(msg, "...") {
		t.Fatalf("message len %d", len(msg))
	}
}

func TestTypnameOf(t *testing.T) {
	for in, want := range map[string]string{
		"BIGSERIAL": "int8", "bigint": "int8", "serial": "int4", "integer": "int4", "int": "int4", "smallint": "int2",
		"boolean": "bool", "text": "text", "VARCHAR(20)": "varchar", "uuid": "uuid", "timestamptz": "timestamptz",
		"timestamp with time zone": "timestamptz", "numeric(10,2)": "numeric", "double precision": "float8", "float": "float8",
		"real": "float4", "double": "float8", "char": "bpchar", "char(3)": "bpchar", "character(3)": "bpchar", "jsonb": "jsonb", "text[]": "_text", "bigint[]": "_int8", "geometry": "geometry",
	} {
		if got := typnameOf(in); got != want {
			t.Errorf("typnameOf(%q) = %q, want %q", in, got, want)
		}
	}
}
