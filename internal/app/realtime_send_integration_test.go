//go:build integration

package app_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/testutil/dbboot"
)

var rtAllowInsert = domain.RealtimePolicy{Operations: []string{"insert"}, WithCheck: "true"}

func sendSetup(t *testing.T, policies ...domain.RealtimePolicy) (domain.OwnerDB, domain.RequestDB) {
	t.Helper()
	return rtSetup(t, rtConfig(policies...))
}

func sendErr(tx domain.Tx, sql string, args ...any) error {
	_, err := tx.Exec(context.Background(), sql, args...)
	return err
}

func sendMust(t *testing.T, tx domain.Tx, sql string, args ...any) {
	t.Helper()
	if err := sendErr(tx, sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func messageCount(t *testing.T, owner domain.OwnerDB, where string, args ...any) int64 {
	t.Helper()
	row, err := owner.QueryRow(context.Background(), `SELECT count(*) AS n FROM realtime.messages WHERE `+where, args...)
	if err != nil {
		t.Fatal(err)
	}
	return row["n"].(int64)
}

func TestRealtimeSendStoresRow(t *testing.T) {
	owner, req := sendSetup(t)
	tx := rtBegin(t, req, rtService)
	sendMust(t, tx, `SELECT realtime.send('{"a":1}'::jsonb, 'ev', 'room:1', true)`)
	row, err := tx.QueryRow(context.Background(), `SELECT id::text AS id, payload->>'id' AS pid, payload->>'a' AS a, event, topic, private, extension, skip_broadcast FROM realtime.messages`)
	if err != nil {
		t.Fatal(err)
	}
	if row["id"] != row["pid"] || row["a"] != "1" || row["event"] != "ev" || row["topic"] != "room:1" ||
		row["private"] != true || row["extension"] != "broadcast" || row["skip_broadcast"] != false {
		t.Errorf("row = %v", row)
	}
	_ = owner
}

func TestRealtimeSendPayloadShapes(t *testing.T) {
	_, req := sendSetup(t)
	cases := []struct{ name, payload, want string }{
		{"array", `'[1,2]'`, `[1, 2]`},
		{"string", `'"s"'`, `"s"`},
		{"number", `'5'`, `5`},
		{"json null", `'null'`, `null`},
		{"explicit id kept", `'{"id":"mine"}'`, `{"id": "mine"}`},
		{"unicode", `'{"t":"héllo 🎉 日本"}'`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tx := rtBegin(t, req, rtService)
			sendMust(t, tx, fmt.Sprintf(`SELECT realtime.send(%s::jsonb, 'e', 't')`, c.payload))
			row, err := tx.QueryRow(context.Background(), `SELECT payload::text AS p, payload->>'t' AS t FROM realtime.messages`)
			if err != nil {
				t.Fatal(err)
			}
			if c.name == "unicode" {
				if row["t"] != "héllo 🎉 日本" {
					t.Errorf("t = %v", row["t"])
				}
				return
			}
			if row["p"] != c.want {
				t.Errorf("payload = %v, want %s", row["p"], c.want)
			}
		})
	}
}

func TestRealtimeSendNullAndEmptyPayload(t *testing.T) {
	_, req := sendSetup(t)
	tx := rtBegin(t, req, rtService)
	sendMust(t, tx, `SELECT realtime.send(NULL::jsonb, 'e', 't')`)
	sendMust(t, tx, `SELECT realtime.send('{}'::jsonb, 'e', 't')`)
	row, err := tx.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE payload IS NULL) AS nulls, count(*) FILTER (WHERE payload ? 'id') AS withid FROM realtime.messages`)
	if err != nil {
		t.Fatal(err)
	}
	if row["nulls"] != int64(1) || row["withid"] != int64(1) {
		t.Errorf("counts = %v", row)
	}
}

func TestRealtimeSendPrivateFlag(t *testing.T) {
	_, req := sendSetup(t)
	tx := rtBegin(t, req, rtService)
	sendMust(t, tx, `SELECT realtime.send('{}'::jsonb, 'e', 'dflt')`)
	sendMust(t, tx, `SELECT realtime.send('{}'::jsonb, 'e', 'pub', false)`)
	sendMust(t, tx, `SELECT realtime.send('{}'::jsonb, 'e', 'priv', true)`)
	rows, err := tx.Query(context.Background(), `SELECT topic, private FROM realtime.messages`)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, r := range rows {
		got[r["topic"].(string)] = r["private"].(bool)
	}
	if !got["dflt"] || got["pub"] || !got["priv"] {
		t.Errorf("private flags = %v", got)
	}
}

func TestRealtimeSendValidation(t *testing.T) {
	_, req := sendSetup(t)
	long := strings.Repeat("a", 255)
	cases := []struct {
		name, topic, event string
		ok                 bool
	}{
		{"valid", "'t'", "'e'", true},
		{"null topic", "NULL", "'e'", false},
		{"empty topic", "''", "'e'", false},
		{"null event", "'t'", "NULL", false},
		{"empty event", "'t'", "''", false},
		{"255 byte event", "'t'", "'" + long + "'", true},
		{"256 byte event", "'t'", "'" + long + "a'", false},
		{"multibyte over 255 bytes", "'t'", "'" + strings.Repeat("é", 128) + "'", false},
		{"multibyte at 254 bytes", "'t'", "'" + strings.Repeat("é", 127) + "'", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tx := rtBegin(t, req, rtService)
			err := sendErr(tx, fmt.Sprintf(`SELECT realtime.send('{}'::jsonb, %s, %s)`, c.event, c.topic))
			if c.ok != (err == nil) {
				t.Errorf("ok=%v err=%v", c.ok, err)
			}
			err = sendErr(tx, fmt.Sprintf(`SELECT realtime.send_binary('\x01'::bytea, %s, %s)`, c.event, c.topic))
			if c.ok && err != nil {
				t.Errorf("send_binary: %v", err)
			}
		})
	}
}

func TestRealtimeSendLargePayloadStoredWhole(t *testing.T) {
	_, req := sendSetup(t)
	tx := rtBegin(t, req, rtService)
	sendMust(t, tx, `SET LOCAL realtime.capture = 'on'`)
	sendMust(t, tx, `SELECT realtime.send(jsonb_build_object('blob', repeat('x', 4000000)), 'big', 't')`)
	row, err := tx.QueryRow(context.Background(), `SELECT length(payload->>'blob')::bigint AS n FROM realtime.messages`)
	if err != nil || row["n"] != int64(4000000) {
		t.Fatalf("stored %v, %v", row, err)
	}
	if got := capDrain(t, tx); kinds(got) != "B" || len(got[0].New["payload"].(map[string]any)["blob"].(string)) != 4000000 {
		t.Errorf("captured %v", kinds(got))
	}
}

func TestRealtimeSendDeniedSwallowed(t *testing.T) {
	owner, req := sendSetup(t)
	tx := rtBegin(t, req, rtAnon)
	sendMust(t, tx, `SET LOCAL realtime.capture = 'on'`)
	sendMust(t, tx, `SELECT realtime.send('{}'::jsonb, 'e', 'denied')`)
	sendMust(t, tx, `SELECT realtime.send_binary('\x01'::bytea, 'e', 'denied')`)
	if got := capDrain(t, tx); len(got) != 0 {
		t.Errorf("denied send captured %v", kinds(got))
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatalf("rpc must stay ok: %v", err)
	}
	if n := messageCount(t, owner, `topic = 'denied'`); n != 0 {
		t.Errorf("denied rows = %d", n)
	}
}

func TestRealtimeSendPolicyByTopic(t *testing.T) {
	owner, req := sendSetup(t, domain.RealtimePolicy{Operations: []string{"insert"}, WithCheck: "realtime.topic() = 'ok'"})
	tx := rtBegin(t, req, rtAnon)
	sendMust(t, tx, `SELECT realtime.send('{}'::jsonb, 'e', 'ok')`)
	sendMust(t, tx, `SELECT realtime.send('{}'::jsonb, 'e', 'bad')`)
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if messageCount(t, owner, `topic = 'ok'`) != 1 || messageCount(t, owner, `topic = 'bad'`) != 0 {
		t.Error("policy not applied per topic")
	}
}

func TestRealtimeSendOtherErrorsPropagate(t *testing.T) {
	owner, req := sendSetup(t, rtAllowInsert)
	if _, err := owner.Exec(context.Background(), `ALTER TABLE realtime.messages ADD CONSTRAINT no_bad CHECK (topic <> 'bad')`); err != nil {
		t.Fatal(err)
	}
	tx := rtBegin(t, req, rtAnon)
	err := sendErr(tx, `SELECT realtime.send('{}'::jsonb, 'e', 'bad')`)
	if err == nil || !strings.Contains(err.Error(), "no_bad") {
		t.Errorf("check violation must propagate, got %v", err)
	}
}

func TestRealtimeSendCreatesMissingPartition(t *testing.T) {
	owner, req := sendSetup(t, rtAllowInsert)
	ctx := context.Background()
	drop := func() {
		if _, err := owner.Exec(ctx, fmt.Sprintf(`DROP TABLE IF EXISTS realtime.messages_%s`, utcDay(0))); err != nil {
			t.Fatal(err)
		}
	}
	drop()
	tx := rtBegin(t, req, rtAnon)
	sendMust(t, tx, `SELECT realtime.send('{}'::jsonb, 'e', 'p1')`)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n := messageCount(t, owner, `topic = 'p1'`); n != 1 {
		t.Fatalf("rows = %d", n)
	}
	drop()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := req.WithRLS(ctx, rtAnon)
			if err != nil {
				errs <- err
				return
			}
			tx, err := req.Begin(c)
			if err != nil {
				errs <- err
				return
			}
			if err := sendErr(tx, `SELECT realtime.send('{}'::jsonb, 'e', 'p2')`); err != nil {
				_ = tx.Rollback(ctx)
				errs <- err
				return
			}
			errs <- tx.Commit(ctx)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent send: %v", err)
		}
	}
	if n := messageCount(t, owner, `topic = 'p2'`); n != 8 {
		t.Errorf("rows = %d, want 8", n)
	}
}

func TestRegressionRealtimeSendNotSilentlyLost(t *testing.T) {
	owner, req := sendSetup(t, rtAllowInsert)
	if _, err := owner.Exec(context.Background(), fmt.Sprintf(`DROP TABLE realtime.messages_%s`, utcDay(0))); err != nil {
		t.Fatal(err)
	}
	tx := rtBegin(t, req, rtAuthed)
	sendMust(t, tx, `SET LOCAL realtime.capture = 'on'`)
	sendMust(t, tx, `SELECT realtime.send('{"k":1}'::jsonb, 'e', 'kept')`)
	if got := capDrain(t, tx); kinds(got) != "B" {
		t.Errorf("captured %q, want B", kinds(got))
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := messageCount(t, owner, `topic = 'kept'`); n != 1 {
		t.Errorf("rows = %d, want 1", n)
	}
}

func TestRealtimeSendBinary(t *testing.T) {
	_, req := sendSetup(t)
	tx := rtBegin(t, req, rtService)
	sendMust(t, tx, `SELECT realtime.send_binary('\x00ff10'::bytea, 'bin', 't')`)
	sendMust(t, tx, `SELECT realtime.send_binary(''::bytea, 'empty', 't')`)
	sendMust(t, tx, `SELECT realtime.send_binary(NULL::bytea, 'null', 't')`)
	rows, err := tx.Query(context.Background(), `SELECT event, encode(binary_payload,'hex') AS h, payload IS NULL AS pnull, extension FROM realtime.messages`)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, r := range rows {
		got[r["event"].(string)] = r["h"]
		if r["pnull"] != true || r["extension"] != "broadcast" {
			t.Errorf("row %v", r)
		}
	}
	if got["bin"] != "00ff10" || got["empty"] != "" || got["null"] != nil {
		t.Errorf("payloads = %v", got)
	}
}

func TestRegressionRealtimeSendUntypedLiteralNotAmbiguous(t *testing.T) {
	_, req := sendSetup(t)
	tx := rtBegin(t, req, rtService)
	sendMust(t, tx, `SELECT realtime.send('{"a":1}', 'e', 't')`)
}

func TestRealtimeFunctionSignaturesMatchSupabase(t *testing.T) {
	owner, _ := sendSetup(t)
	want := map[string]string{
		"send":              "payload jsonb, event text, topic text, private boolean DEFAULT true",
		"send_binary":       "payload bytea, event text, topic text, private boolean DEFAULT true",
		"broadcast_changes": "topic_name text, event_name text, operation text, table_name text, table_schema text, new record, old record, level text DEFAULT 'ROW'::text",
	}
	for name, sig := range want {
		row, err := owner.QueryRow(context.Background(), `SELECT pg_get_function_arguments(p.oid) AS a, pg_get_function_result(p.oid) AS r, p.prosecdef AS def
			FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'realtime' AND p.proname = $1`, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if row["a"] != sig || row["r"] != "void" || row["def"] != false {
			t.Errorf("%s = %v", name, row)
		}
	}
}

func TestBroadcastChangesStatementLevelRaises(t *testing.T) {
	_, req := sendSetup(t)
	tx := rtBegin(t, req, rtService)
	err := sendErr(tx, `SELECT realtime.broadcast_changes('t', 'e', 'INSERT', 'tbl', 'public', NULL::record, NULL::record, 'STATEMENT')`)
	if err == nil || !strings.Contains(err.Error(), "function can only be triggered for each row, not for each statement") {
		t.Errorf("err = %v", err)
	}
}

func TestBroadcastChangesUnexpectedOperationRaises(t *testing.T) {
	_, req := sendSetup(t)
	tx := rtBegin(t, req, rtService)
	err := sendErr(tx, `SELECT realtime.broadcast_changes('t', 'e', 'TRUNCATE', 'tbl', 'public', NULL::record, NULL::record)`)
	if err == nil || !strings.Contains(err.Error(), "Unexpected operation type") {
		t.Errorf("err = %v", err)
	}
}

func TestBroadcastChangesFromTrigger(t *testing.T) {
	owner, req := sendSetup(t)
	ctx := context.Background()
	for _, ddl := range []string{
		`CREATE TABLE public.todos (id int PRIMARY KEY, title text)`,
		`CREATE FUNCTION public.todos_bc() RETURNS trigger LANGUAGE plpgsql AS $$
		 BEGIN
		   PERFORM realtime.broadcast_changes('todos:' || coalesce(NEW.id, OLD.id)::text, TG_OP, TG_OP, TG_TABLE_NAME, TG_TABLE_SCHEMA, NEW, OLD, TG_LEVEL);
		   RETURN NULL;
		 END $$`,
		`CREATE TRIGGER todos_bc AFTER INSERT OR UPDATE OR DELETE ON public.todos FOR EACH ROW EXECUTE FUNCTION public.todos_bc()`,
		`GRANT ALL ON public.todos TO service_role`,
	} {
		if _, err := owner.Exec(ctx, ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	tx := rtBegin(t, req, rtService)
	sendMust(t, tx, `SET LOCAL realtime.capture = 'on'`)
	sendMust(t, tx, `INSERT INTO public.todos VALUES (1, 'a')`)
	sendMust(t, tx, `UPDATE public.todos SET title = 'b' WHERE id = 1`)
	sendMust(t, tx, `DELETE FROM public.todos WHERE id = 1`)
	got := capDrain(t, tx)
	if kinds(got) != "BBB" {
		t.Fatalf("kinds = %q", kinds(got))
	}
	for i, op := range []string{"INSERT", "UPDATE", "DELETE"} {
		n := got[i].New
		p := n["payload"].(map[string]any)
		if n["topic"] != "todos:1" || n["event"] != op || n["private"] != true ||
			p["operation"] != op || p["table"] != "todos" || p["schema"] != "public" {
			t.Errorf("%s message = %v", op, n)
		}
	}
	p := func(i int) map[string]any { return got[i].New["payload"].(map[string]any) }
	if p(0)["old_record"] != nil || p(0)["record"].(map[string]any)["title"] != "a" {
		t.Errorf("insert payload = %v", p(0))
	}
	if p(1)["old_record"].(map[string]any)["title"] != "a" || p(1)["record"].(map[string]any)["title"] != "b" {
		t.Errorf("update payload = %v", p(1))
	}
	if p(2)["record"] != nil || p(2)["old_record"].(map[string]any)["title"] != "b" {
		t.Errorf("delete payload = %v", p(2))
	}
}

func TestCaptureMessagesPartitioned(t *testing.T) {
	for _, img := range []string{"postgres:14-alpine", "postgres:17-alpine"} {
		t.Run(img, func(t *testing.T) {
			owner, _ := dbboot.StartContainer(t, img)
			if err := app.NewMigrator(owner).Apply(context.Background(), rtConfig()); err != nil {
				t.Fatalf("apply: %v", err)
			}
			tx := capTx(t, owner, true)
			capExec(t, tx, `SELECT realtime.maintain()`)
			capExec(t, tx, fmt.Sprintf(`INSERT INTO realtime.messages (topic, extension, event, private, payload, inserted_at) VALUES
				('a','broadcast','e1',true,'{"n":1}', timezone('utc', now())),
				('b','broadcast','e2',false,'{"n":2}', timezone('utc', now()) + interval '1 day')`))
			capExec(t, tx, `INSERT INTO realtime.messages (topic, extension, event, binary_payload) VALUES ('c','broadcast','e3','\x00ff'::bytea)`)
			got := capDrain(t, tx)
			if kinds(got) != "BBB" || got[0].TotalCount != 3 {
				t.Fatalf("kinds=%q total=%d", kinds(got), got[0].TotalCount)
			}
			if got[0].New["topic"] != "a" || got[0].New["private"] != true || got[1].New["topic"] != "b" || got[1].New["private"] != false {
				t.Errorf("rows = %v %v", got[0].New, got[1].New)
			}
			if got[0].New["id"] == nil || got[0].New["payload"].(map[string]any)["n"] != float64(1) || got[0].New["binary_payload"] != nil {
				t.Errorf("json row = %v", got[0].New)
			}
			bin, _ := base64.StdEncoding.DecodeString(got[2].New["binary_payload"].(string))
			if string(bin) != "\x00\xff" || got[2].New["payload"] != nil {
				t.Errorf("binary row = %v", got[2].New)
			}
		})
	}
}

func TestCaptureMessagesLongBinaryBase64HasNoNewlines(t *testing.T) {
	_, req := sendSetup(t)
	tx := rtBegin(t, req, rtService)
	sendMust(t, tx, `SET LOCAL realtime.capture = 'on'`)
	sendMust(t, tx, `SELECT realtime.send_binary(decode(repeat('ab', 500), 'hex'), 'e', 't')`)
	got := capDrain(t, tx)
	b, _ := got[0].New["binary_payload"].(string)
	if strings.ContainsAny(b, "\n\r") {
		t.Error("base64 contains line breaks")
	}
	if raw, err := base64.StdEncoding.DecodeString(b); err != nil || len(raw) != 500 {
		t.Errorf("decoded %d bytes, err %v", len(raw), err)
	}
}

func TestSkipBroadcastNotCaptured(t *testing.T) {
	owner, req := sendSetup(t, domain.RealtimePolicy{Operations: []string{"select", "insert"}, Using: "true", WithCheck: "true"})
	tx := capTx(t, owner, true)
	capExec(t, tx, `INSERT INTO realtime.messages (topic, extension, event, skip_broadcast) VALUES ('s','broadcast','skipped',true)`)
	capExec(t, tx, `INSERT INTO realtime.messages (topic, extension, event) VALUES ('s','presence','pres')`)
	capExec(t, tx, `INSERT INTO realtime.messages (topic, extension, event) VALUES ('s','broadcast','live')`)
	got := capDrain(t, tx)
	if len(got) != 1 || got[0].New["event"] != "live" {
		t.Errorf("captured %+v, want only the live broadcast row", got)
	}
	atx := rtBegin(t, req, rtAuthed)
	sendMust(t, atx, `SET LOCAL realtime.capture = 'on'`)
	if _, err := atx.Query(context.Background(), `SELECT * FROM realtime.authorize('s', ARRAY['broadcast','presence'], ARRAY['broadcast','presence'])`); err != nil {
		t.Fatal(err)
	}
	if got := capDrain(t, atx); len(got) != 0 {
		t.Errorf("authorize probes captured: %v", kinds(got))
	}
}

func TestCaptureMessagesOutsideServeStoresButEmitsNothing(t *testing.T) {
	_, req := sendSetup(t)
	tx := rtBegin(t, req, rtService)
	sendMust(t, tx, `SELECT realtime.send('{}'::jsonb, 'e', 'quiet')`)
	if got := capDrain(t, tx); len(got) != 0 {
		t.Errorf("captured without GUC: %v", kinds(got))
	}
	if row, _ := tx.QueryRow(context.Background(), `SELECT count(*) AS n FROM realtime.messages`); row["n"] != int64(1) {
		t.Errorf("row not stored: %v", row)
	}
}

func TestCaptureMessagesRollbackEmitsNothing(t *testing.T) {
	_, req := sendSetup(t)
	tx := rtBegin(t, req, rtService)
	sendMust(t, tx, `SET LOCAL realtime.capture = 'on'`)
	sendMust(t, tx, `SAVEPOINT s`)
	sendMust(t, tx, `SELECT realtime.send('{}'::jsonb, 'gone', 't')`)
	sendMust(t, tx, `ROLLBACK TO s`)
	sendMust(t, tx, `SELECT realtime.send('{}'::jsonb, 'kept', 't')`)
	got := capDrain(t, tx)
	if len(got) != 1 || got[0].New["event"] != "kept" || got[0].TotalCount != 1 {
		t.Errorf("captured %+v", got)
	}
	if err := tx.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestCaptureMessagesCapAndZeroRows(t *testing.T) {
	_, req := sendSetup(t)
	tx := rtBegin(t, req, rtService)
	sendMust(t, tx, `SET LOCAL realtime.capture = 'on'`)
	sendMust(t, tx, `SET LOCAL realtime.max_changes = '2'`)
	sendMust(t, tx, `INSERT INTO realtime.messages (topic, extension, event) SELECT 'x', 'broadcast', 'e' WHERE false`)
	if got := capDrain(t, tx); len(got) != 0 {
		t.Fatalf("zero-row insert captured %v", kinds(got))
	}
	for i := 0; i < 5; i++ {
		sendMust(t, tx, `SELECT realtime.send('{}'::jsonb, 'e', 't')`)
	}
	got := capDrain(t, tx)
	if kinds(got) != "BBB" || got[0].TotalCount != 3 {
		t.Errorf("kinds=%q total=%d, want BBB total 3", kinds(got), got[0].TotalCount)
	}
}

func TestRPCBodyCallingRealtimeSendMigrates(t *testing.T) {
	announce := domain.Function{
		Language: "sql", Volatility: "volatile", Security: "invoker",
		Returns: domain.FuncReturn{Type: "void"},
		Args:    []domain.FuncArg{{Name: "msg", Type: "text"}},
		Body:    `SELECT realtime.send(jsonb_build_object('m', msg), 'announce', 'room:1', true)`,
	}
	run := func(t *testing.T, owner domain.OwnerDB, req domain.RequestDB) {
		tx := rtBegin(t, req, rtAnon)
		sendMust(t, tx, `SET LOCAL realtime.capture = 'on'`)
		sendMust(t, tx, `SELECT public.announce('hi')`)
		if got := capDrain(t, tx); len(got) != 0 {
			t.Errorf("anon without policy captured %v", kinds(got))
		}
		stx := rtBegin(t, req, rtService)
		sendMust(t, stx, `SET LOCAL realtime.capture = 'on'`)
		sendMust(t, stx, `SELECT public.announce('hi')`)
		got := capDrain(t, stx)
		if kinds(got) != "B" || got[0].New["payload"].(map[string]any)["m"] != "hi" {
			t.Errorf("captured %+v", got)
		}
	}
	t.Run("from scratch", func(t *testing.T) {
		cfg := rtConfig()
		cfg.RPC = map[string]domain.Function{"announce": announce}
		owner, req := rtSetup(t, cfg)
		run(t, owner, req)
	})
	t.Run("update", func(t *testing.T) {
		owner, req := rtSetup(t, rtConfig())
		cfg := rtConfig()
		cfg.RPC = map[string]domain.Function{"announce": announce}
		if err := app.NewMigrator(owner).Apply(context.Background(), cfg); err != nil {
			t.Fatalf("update: %v", err)
		}
		run(t, owner, req)
	})
}

func TestRealtimeSendProvisioningIdempotent(t *testing.T) {
	owner, _ := sendSetup(t)
	for i := 0; i < 2; i++ {
		if err := app.NewMigrator(owner).Apply(context.Background(), rtConfig()); err != nil {
			t.Fatalf("reapply %d: %v", i, err)
		}
	}
	row, err := owner.QueryRow(context.Background(), `SELECT count(*) AS n FROM pg_trigger WHERE tgrelid = 'realtime.messages'::regclass AND tgname = 'inz_rt_msg'`)
	if err != nil || row["n"] != int64(1) {
		t.Errorf("inz_rt_msg triggers = %v, %v", row, err)
	}
}


func TestBroadcastChangesNullOperationRaises(t *testing.T) {
	_, req := sendSetup(t)
	for _, op := range []string{"NULL", "''", "'insert'"} {
		tx := rtBegin(t, req, rtService)
		err := sendErr(tx, `SELECT realtime.broadcast_changes('t', 'e', `+op+`, 'tbl', 'public', NULL::record, NULL::record)`)
		_ = tx.Rollback(context.Background())
		if err == nil || !strings.Contains(err.Error(), "Unexpected operation type") {
			t.Errorf("operation %s: err = %v", op, err)
		}
	}
}
