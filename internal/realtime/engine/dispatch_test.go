package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

func (t *fakeTx) QuerySessions(_ context.Context, stmts []domain.SessionStmt, _ time.Duration) ([][]map[string]any, error) {
	t.f.mu.Lock()
	t.f.batches++
	fn := t.f.sessions
	t.f.mu.Unlock()
	if fn == nil {
		return allowAllOrds(stmts), nil
	}
	return fn(stmts)
}

func allowAllOrds(stmts []domain.SessionStmt) [][]map[string]any {
	out := make([][]map[string]any, len(stmts))
	for i, s := range stmts {
		lit, _ := s.Args[0].(string)
		for _, p := range strings.Split(strings.Trim(lit, "{}"), ",") {
			if n, err := strconv.Atoi(p); err == nil {
				out[i] = append(out[i], map[string]any{"ord": int32(n)})
			}
		}
	}
	return out
}

func ptr[T any](v T) *T { return &v }

func dispCfg() *domain.Config {
	rt := &domain.TableRealtime{}
	fields := []domain.Field{{Name: "id", Type: "bigint", PrimaryKey: true}, {Name: "body", Type: "text"}, {Name: "room", Type: "int"}}
	return &domain.Config{Version: 1, Realtime: &domain.Realtime{}, Tables: map[string]domain.Table{
		"messages": {Realtime: rt, RLSEnabled: ptr(true), Fields: fields},
		"plain":    {Realtime: rt, Fields: fields},
		"full":     {Realtime: &domain.TableRealtime{Old: "full"}, RLSEnabled: ptr(true), Fields: fields},
		"nopk":     {Realtime: rt, Fields: []domain.Field{{Name: "body", Type: "text"}}},
	}}
}

type bnd2 struct {
	conn, topic, gw, role, user string
	id                          int
	event, filter, table        string
	cols                        []string
	exp                         int64
}

func (b bnd2) row() map[string]any {
	if b.event == "" {
		b.event = "*"
	}
	if b.table == "" {
		b.table = "messages"
	}
	if b.role == "" {
		b.role = "authenticated"
	}
	if b.gw == "" {
		b.gw = "gw1"
	}
	var cols any
	if b.cols != nil {
		cols = anySlice(b.cols)
	}
	return map[string]any{
		"conn_id": b.conn, "topic": b.topic, "join_ref": "j-" + b.conn, "role": b.role, "user_id": b.user, "email": "",
		"claims": "{}", "token_exp": b.exp, "gw": b.gw, "url": "http://" + b.gw, "ord": int16(0), "id": int32(b.id),
		"event": b.event, "schema_name": "public", "table_name": b.table, "filter": b.filter, "columns": cols,
	}
}

func anySlice(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

type dfix struct {
	*fix
	bind     []map[string]any
	bindCall int
}

func newDfix(t testing.TB, bs ...bnd2) *dfix {
	f := &dfix{fix: newFix(t)}
	f.cfg = dispCfg()
	for _, b := range bs {
		f.bind = append(f.bind, b.row())
	}
	f.db.handler = func(sql string, args []any) ([]map[string]any, error) {
		if sql == sqlDispatchBindings {
			f.bindCall++
			return f.bind, nil
		}
		return f.handle(sql, args)
	}
	return f
}

func gens(tables ...string) []domain.Gen {
	var out []domain.Gen
	for _, t := range tables {
		out = append(out, domain.Gen{Schema: "public", Table: t, Gen: 1})
	}
	return out
}

func cap2(seq int64, kind byte, table, newJSON, oldJSON string) domain.Captured {
	c := chg(kind, newJSON, oldJSON)
	c.Seq, c.Table, c.Total = seq, table, 1
	return c
}

func (f *dfix) run(rows ...domain.Captured) {
	f.t.Helper()
	tabs := map[string]bool{}
	for _, r := range rows {
		tabs[r.Table] = true
	}
	var names []string
	for k := range tabs {
		names = append(names, k)
	}
	slices.Sort(names)
	f.e.Dispatch(WithHost(context.Background(), "h"), rows, gens(names...))
}

type sent struct {
	event string
	data  map[string]any
	to    []realtime.Recipient
	url   string
}

func (f *dfix) sent() []sent {
	f.sender.mu.Lock()
	defer f.sender.mu.Unlock()
	var out []sent
	urls := make([]string, 0, len(f.sender.batches))
	for u := range f.sender.batches {
		urls = append(urls, u)
	}
	slices.Sort(urls)
	for _, u := range urls {
		for _, b := range f.sender.batches[u] {
			for _, m := range b.Messages {
				var d map[string]any
				if err := json.Unmarshal(m.Data, &d); err != nil {
					f.t.Fatal(err)
				}
				out = append(out, sent{m.Event, d, m.To, u})
			}
		}
	}
	return out
}

func recipientConns(s []sent) []string {
	var out []string
	for _, m := range s {
		for _, r := range m.to {
			out = append(out, r.Conn)
		}
	}
	slices.Sort(out)
	return out
}

func msgRow(id int) string { return fmt.Sprintf(`{"id":%d,"body":"b","room":1}`, id) }

func TestDispatchDedupesIdentities(t *testing.T) {
	f := newDfix(t,
		bnd2{conn: "c1", topic: "realtime:a", user: testUA, id: 1},
		bnd2{conn: "c2", topic: "realtime:a", user: testUA, id: 1},
		bnd2{conn: "c3", topic: "realtime:b", user: testUA, id: 2},
		bnd2{conn: "c4", topic: "realtime:a", user: testUB, id: 1},
	)
	f.run(cap2(1, 'I', "messages", msgRow(1), ""))
	if f.db.batches != 1 {
		t.Fatalf("batches = %d, want 1", f.db.batches)
	}
	if got := recipientConns(f.sent()); strings.Join(got, ",") != "c1,c2,c3,c4" {
		t.Fatalf("recipients %v", got)
	}
	var seen []string
	f.db.sessions = func(stmts []domain.SessionStmt) ([][]map[string]any, error) {
		for _, s := range stmts {
			seen = append(seen, s.Session.UserID)
		}
		return allowAllOrds(stmts), nil
	}
	f.sender.batches = nil
	f.run(cap2(1, 'I', "messages", msgRow(1), ""))
	slices.Sort(seen)
	if strings.Join(seen, ",") != testUA+","+testUB {
		t.Fatalf("one statement per distinct identity, got %v", seen)
	}
}

func TestDispatchGroupsByGateway(t *testing.T) {
	f := newDfix(t,
		bnd2{conn: "c1", topic: "realtime:a", gw: "gw1", id: 1, table: "plain"},
		bnd2{conn: "c2", topic: "realtime:a", gw: "gw2", id: 1, table: "plain"},
		bnd2{conn: "c3", topic: "realtime:b", gw: "gw2", id: 1, table: "plain"},
	)
	f.run(cap2(1, 'I', "plain", msgRow(1), ""), cap2(2, 'I', "plain", msgRow(2), ""))
	f.sender.mu.Lock()
	defer f.sender.mu.Unlock()
	if len(f.sender.batches["http://gw1"]) != 1 || len(f.sender.batches["http://gw2"]) != 1 {
		t.Fatalf("one /send per gateway: %v", f.sender.batches)
	}
	if got := len(f.sender.batches["http://gw2"][0].Messages); got != 2 {
		t.Fatalf("gw2 messages = %d, want one per change", got)
	}
	if f.db.batches != 0 {
		t.Fatal("non-rls table must skip the rls batch")
	}
}

func TestDispatchIDsPerChannel(t *testing.T) {
	f := newDfix(t,
		bnd2{conn: "c1", topic: "realtime:a", id: 11, table: "plain"},
		bnd2{conn: "c1", topic: "realtime:a", id: 12, table: "plain", event: "INSERT"},
		bnd2{conn: "c1", topic: "realtime:a", id: 13, table: "plain", event: "DELETE"},
		bnd2{conn: "c1", topic: "realtime:a", id: 11, table: "plain"},
		bnd2{conn: "c2", topic: "realtime:b", id: 21, table: "plain", filter: "room=eq.9"},
	)
	f.run(cap2(1, 'I', "plain", msgRow(1), ""))
	s := f.sent()
	if len(s) != 1 || len(s[0].to) != 1 || s[0].to[0].Conn != "c1" {
		t.Fatalf("sent %+v", s)
	}
	if got := s[0].to[0].IDs; !slices.Equal(got, []int{11, 12}) {
		t.Fatalf("ids = %v", got)
	}
	if s[0].to[0].JoinRef != "j-c1" || s[0].to[0].Topic != "realtime:a" {
		t.Fatalf("recipient %+v", s[0].to[0])
	}
}

func TestMixedSelectOneFramePerSet(t *testing.T) {
	f := newDfix(t,
		bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "plain"},
		bnd2{conn: "c1", topic: "realtime:a", id: 2, table: "plain", cols: []string{"body"}},
		bnd2{conn: "c1", topic: "realtime:a", id: 3, table: "plain", cols: []string{"body"}},
		bnd2{conn: "c2", topic: "realtime:a", id: 1, table: "plain"},
	)
	f.run(cap2(1, 'I', "plain", msgRow(1), ""))
	s := f.sent()
	if len(s) != 2 {
		t.Fatalf("want 2 frames (full, select), got %d", len(s))
	}
	for _, m := range s {
		rec := m.data["record"].(map[string]any)
		switch len(m.to) {
		case 2:
			if len(rec) != 3 || m.to[0].IDs[0] != 1 {
				t.Fatalf("full frame %v %v", rec, m.to)
			}
		case 1:
			if len(rec) != 2 || !slices.Equal(m.to[0].IDs, []int{2, 3}) {
				t.Fatalf("select frame %v %v", rec, m.to)
			}
		default:
			t.Fatalf("recipients %v", m.to)
		}
	}
}

func TestDispatchTooManyChanges(t *testing.T) {
	f := newDfix(t,
		bnd2{conn: "c1", topic: "realtime:a", id: 1},
		bnd2{conn: "c1", topic: "realtime:a", id: 2, event: "DELETE"},
		bnd2{conn: "c2", topic: "realtime:b", id: 1, table: "plain"},
		bnd2{conn: "c3", topic: "realtime:c", id: 1, table: "full"},
	)
	over := cap2(1, 'I', "messages", msgRow(1), "")
	over.Total = 5000
	marker := domain.Captured{Seq: 2, Kind: 'X', Schema: "public", Table: "plain", Total: 5000}
	f.run(over, marker)
	s := f.sent()
	if len(s) != 2 {
		t.Fatalf("one system push per affected channel, got %d: %+v", len(s), s)
	}
	for _, m := range s {
		if m.event != "system" || m.data["status"] != "error" || m.data["extension"] != "postgres_changes" {
			t.Fatalf("bad push %+v", m)
		}
		if msg := m.data["message"].(string); msg != "TooManyChanges: 5000 changes in one transaction exceed max_changes_per_tx (1000); refetch" {
			t.Fatalf("message %q", msg)
		}
	}
	if recipientConns(s)[0] != "c1" || recipientConns(s)[1] != "c2" {
		t.Fatalf("recipients %v", recipientConns(s))
	}
	if s[0].data["channel"] != "a" {
		t.Fatalf("channel = %v", s[0].data["channel"])
	}
	if f.db.batches != 0 {
		t.Fatal("no rls on overflow")
	}
	var prom strings.Builder
	f.e.d.Metrics.WriteProm(&prom)
	for _, want := range []string{`table="messages",type="too_many"} 1`, `table="plain",type="too_many"} 1`} {
		if !strings.Contains(prom.String(), want) {
			t.Errorf("missing metric %s", want)
		}
	}
}

func TestDispatchTooManyChangesCountsPerTable(t *testing.T) {
	f := newDfix(t,
		bnd2{conn: "c1", topic: "realtime:a", id: 1},
		bnd2{conn: "c2", topic: "realtime:b", id: 1, table: "plain"},
	)
	a := cap2(1, 'I', "messages", msgRow(1), "")
	a.Total = 5000
	b := cap2(2, 'I', "plain", msgRow(2), "")
	b.Total = 1001
	f.run(a, b)
	got := map[string]string{}
	for _, m := range f.sent() {
		got[m.to[0].Conn], _ = m.data["message"].(string)
	}
	if !strings.Contains(got["c1"], "TooManyChanges: 5000 changes") || !strings.Contains(got["c2"], "more than 1000 changes") {
		t.Fatalf("each table needs its own count: %v", got)
	}
}

func TestDispatchTooManyChangesMarkerOnlyCountUnknown(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "plain"})
	f.run(domain.Captured{Seq: 1, Kind: 'X', Schema: "public", Table: "plain", Total: 1001})
	s := f.sent()
	want := "TooManyChanges: more than 1000 changes in one transaction exceed max_changes_per_tx (1000); refetch"
	if len(s) != 1 || s[0].data["message"] != want {
		t.Fatalf("sent %+v", s)
	}
}

func TestDispatchTooManyChangesCappedCountSaysMoreThan(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "plain"})
	over := cap2(1, 'I', "plain", msgRow(1), "")
	over.Total = 1001
	f.run(over)
	want := "TooManyChanges: more than 1000 changes in one transaction exceed max_changes_per_tx (1000); refetch"
	if s := f.sent(); len(s) != 1 || s[0].data["message"] != want {
		t.Fatalf("sent %+v", s)
	}
}

func TestDispatchOverTxDoesNotSwallowOtherTxInBatch(t *testing.T) {
	f := newDfix(t,
		bnd2{conn: "c1", topic: "realtime:a", id: 1},
		bnd2{conn: "c2", topic: "realtime:b", id: 1, table: "plain"},
	)
	normal := cap2(1, 'I', "messages", msgRow(1), "")
	normal.Total = 1
	over := cap2(2, 'I', "plain", msgRow(2), "")
	over.Total = 1001
	marker := domain.Captured{Seq: 3, Kind: 'X', Schema: "public", Table: "plain", Total: 1001}
	f.run(normal, over, marker)
	s := f.sent()
	if len(s) != 2 {
		t.Fatalf("want one event and one too-many push, got %+v", s)
	}
	var events, systems int
	for _, m := range s {
		switch m.event {
		case "postgres_changes":
			events++
			if m.to[0].Conn != "c1" {
				t.Fatalf("event went to %v", m.to)
			}
		case "system":
			systems++
			if m.to[0].Conn != "c2" {
				t.Fatalf("too-many went to %v", m.to)
			}
		}
	}
	if events != 1 || systems != 1 {
		t.Fatalf("events=%d systems=%d", events, systems)
	}
}

func TestDispatchExactlyAtCapSendsEvents(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "plain"})
	c := cap2(1, 'I', "plain", msgRow(1), "")
	c.Total = 1000
	f.run(c)
	if s := f.sent(); len(s) != 1 || s[0].event != "postgres_changes" {
		t.Fatalf("sent %+v", s)
	}
}

func TestDispatchSkipsDeleteRLSCheck(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "full"})
	f.run(cap2(1, 'D', "full", "", `{"id":7,"body":"secret","room":1}`))
	if f.db.batches != 0 {
		t.Fatal("delete cannot be rls checked")
	}
	s := f.sent()
	if len(s) != 1 {
		t.Fatalf("sent %d", len(s))
	}
	if old := s[0].data["old_record"].(map[string]any); len(old) != 1 || old["id"] != float64(7) {
		t.Fatalf("old_record leaked: %v", old)
	}
}

func TestDispatchIgnoresUnknownKinds(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "plain"})
	f.run(cap2(1, 'B', "plain", "", ""), cap2(2, 'T', "plain", msgRow(1), ""), cap2(3, 0, "plain", "", ""))
	if len(f.sent()) != 0 {
		t.Fatal("unknown kinds must not produce changes events")
	}
}

func TestDispatchRLSDenyAndAllow(t *testing.T) {
	f := newDfix(t,
		bnd2{conn: "c1", topic: "realtime:a", user: testUA, id: 1},
		bnd2{conn: "c2", topic: "realtime:b", user: testUB, id: 1},
	)
	f.db.sessions = func(stmts []domain.SessionStmt) ([][]map[string]any, error) {
		out := make([][]map[string]any, len(stmts))
		for i, s := range stmts {
			if s.Session.UserID == testUA {
				out[i] = []map[string]any{{"ord": int32(0)}}
			}
		}
		return out, nil
	}
	f.run(cap2(1, 'I', "messages", msgRow(1), ""))
	if got := recipientConns(f.sent()); len(got) != 1 || got[0] != "c1" {
		t.Fatalf("recipients %v", got)
	}
	var prom strings.Builder
	f.e.d.Metrics.WriteProm(&prom)
	if !strings.Contains(prom.String(), `result="allow"} 1`) || !strings.Contains(prom.String(), `result="deny"} 1`) {
		t.Fatalf("metrics: %s", prom.String())
	}
}

func TestDispatchRLSFailsClosed(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", user: testUA, id: 1})
	f.db.sessions = func([]domain.SessionStmt) ([][]map[string]any, error) { return nil, errors.New("boom") }
	f.run(cap2(1, 'I', "messages", msgRow(1), ""))
	if len(f.sent()) != 0 {
		t.Fatal("rls error must drop events")
	}
	var prom strings.Builder
	f.e.d.Metrics.WriteProm(&prom)
	if !strings.Contains(prom.String(), `result="error"} 1`) {
		t.Fatalf("metrics: %s", prom.String())
	}
}

func TestDispatchRLSBadIdentityIsolated(t *testing.T) {
	var bs []bnd2
	for i := range 6 {
		user := fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
		bs = append(bs, bnd2{conn: fmt.Sprintf("c%d", i), topic: "realtime:a", user: user, id: 1})
	}
	f := newDfix(t, bs...)
	bad := "00000000-0000-0000-0000-000000000003"
	f.db.sessions = func(stmts []domain.SessionStmt) ([][]map[string]any, error) {
		for _, s := range stmts {
			if s.Session.UserID == bad {
				return nil, errors.New("policy blew up")
			}
		}
		return allowAllOrds(stmts), nil
	}
	f.run(cap2(1, 'I', "messages", msgRow(1), ""))
	got := recipientConns(f.sent())
	if strings.Join(got, ",") != "c0,c1,c2,c4,c5" {
		t.Fatalf("one failing identity must not deny the others: %v", got)
	}
}

func TestDispatchRLSChunksIdentities(t *testing.T) {
	var bs []bnd2
	for i := range 450 {
		bs = append(bs, bnd2{conn: fmt.Sprintf("c%d", i), topic: "realtime:a", user: fmt.Sprintf("00000000-0000-0000-0000-%012d", i), id: 1})
	}
	f := newDfix(t, bs...)
	f.run(cap2(1, 'I', "messages", msgRow(1), ""))
	if f.db.batches != 3 {
		t.Fatalf("batches = %d, want 3 (200+200+50)", f.db.batches)
	}
	if n := len(recipientConns(f.sent())); n != 450 {
		t.Fatalf("recipients = %d", n)
	}
}

func TestDispatchRLSChunksPKs(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", user: testUA, id: 1})
	var rows []domain.Captured
	for i := range maxPKsPerStmt + 5 {
		rows = append(rows, cap2(int64(i), 'I', "messages", msgRow(i), ""))
	}
	var stmts int
	f.db.sessions = func(s []domain.SessionStmt) ([][]map[string]any, error) {
		stmts = len(s)
		return allowAllOrds(s), nil
	}
	f.e.Dispatch(WithHost(context.Background(), "h"), rows, gens("messages"))
	if stmts != 2 {
		t.Fatalf("statements = %d, want 2", stmts)
	}
	if n := len(f.sent()); n != len(rows) {
		t.Fatalf("messages = %d", n)
	}
}

func TestDispatchServiceRoleAndNoRLSSkipCheck(t *testing.T) {
	f := newDfix(t,
		bnd2{conn: "c1", topic: "realtime:a", role: "service_role", id: 1},
		bnd2{conn: "c2", topic: "realtime:b", role: "anon", id: 1, table: "plain"},
	)
	f.run(cap2(1, 'I', "messages", msgRow(1), ""), cap2(2, 'I', "plain", msgRow(1), ""))
	if f.db.batches != 0 {
		t.Fatal("service role and non rls tables skip the check")
	}
	if got := recipientConns(f.sent()); len(got) != 2 {
		t.Fatalf("recipients %v", got)
	}
}

func TestDispatchFilterAndEventMatch(t *testing.T) {
	f := newDfix(t,
		bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "plain", filter: "room=eq.1"},
		bnd2{conn: "c2", topic: "realtime:b", id: 1, table: "plain", filter: "room=eq.2"},
		bnd2{conn: "c3", topic: "realtime:c", id: 1, table: "plain", event: "UPDATE"},
		bnd2{conn: "c4", topic: "realtime:d", id: 1, table: "plain", filter: "gone=eq.2"},
		bnd2{conn: "c5", topic: "realtime:e", id: 1, table: "plain", filter: "room=eq.nope"},
	)
	f.run(cap2(1, 'I', "plain", msgRow(1), ""))
	if got := recipientConns(f.sent()); strings.Join(got, ",") != "c1" {
		t.Fatalf("recipients %v", got)
	}
}

func TestDispatchDeleteFilterSeesTrimmedOld(t *testing.T) {
	old := `{"id":7,"body":"x","room":1}`
	f := newDfix(t,
		bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "plain", filter: "room=eq.1"},
		bnd2{conn: "c2", topic: "realtime:b", id: 1, table: "plain", filter: "id=eq.7"},
	)
	f.run(cap2(1, 'D', "plain", "", old))
	if got := recipientConns(f.sent()); strings.Join(got, ",") != "c2" {
		t.Fatalf("non-pk filter must not match with old: pk, got %v", got)
	}
}

func TestRegressionRLSDeleteFilterSeesPKOnly(t *testing.T) {
	old := `{"id":7,"body":"x","room":1}`
	f := newDfix(t,
		bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "full", filter: "room=eq.1", role: "service_role"},
		bnd2{conn: "c2", topic: "realtime:b", id: 1, table: "full", filter: "room=eq.2", role: "service_role"},
		bnd2{conn: "c3", topic: "realtime:c", id: 1, table: "full", filter: "id=eq.7", role: "service_role"},
	)
	f.run(cap2(1, 'D', "full", "", old))
	if got := recipientConns(f.sent()); strings.Join(got, ",") != "c3" {
		t.Fatalf("a non-pk filter must not probe a hidden deleted row, got %v", got)
	}
	if old := f.sent()[0].data["old_record"].(map[string]any); len(old) != 1 {
		t.Fatalf("old_record %v", old)
	}
}

func TestDispatchExpiredTokenAndMissingTableSkipped(t *testing.T) {
	f := newDfix(t,
		bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "plain", exp: time.Now().Add(-time.Minute).Unix()},
		bnd2{conn: "c2", topic: "realtime:b", id: 1, table: "plain", exp: time.Now().Add(time.Hour).Unix()},
		bnd2{conn: "c3", topic: "realtime:c", id: 1, table: "ghost"},
	)
	f.run(cap2(1, 'I', "plain", msgRow(1), ""), cap2(2, 'I', "ghost", msgRow(1), ""))
	if got := recipientConns(f.sent()); strings.Join(got, ",") != "c2" {
		t.Fatalf("recipients %v", got)
	}
}

func TestDispatchNoPKTableDelivered(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "nopk", role: "anon"})
	f.run(cap2(1, 'I', "nopk", `{"body":"x"}`, ""))
	s := f.sent()
	if len(s) != 1 || s[0].data["record"] != nil || s[0].data["errors"].([]any)[0] != "Error 400: Bad Request, no primary key" {
		t.Fatalf("sent %+v", s)
	}
	if f.db.batches != 0 {
		t.Fatal("no pk means no rls statement")
	}
}

func TestDispatchBindingCache(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "plain"})
	row := cap2(1, 'I', "plain", msgRow(1), "")
	f.run(row)
	f.run(row)
	if f.bindCall != 1 {
		t.Fatalf("same gen must hit the cache, binding queries = %d", f.bindCall)
	}
	f.e.Dispatch(WithHost(context.Background(), "h"), []domain.Captured{row}, []domain.Gen{{Schema: "public", Table: "plain", Gen: 2}})
	if f.bindCall != 2 {
		t.Fatalf("new gen must reload, binding queries = %d", f.bindCall)
	}
	f.e.Dispatch(WithHost(context.Background(), "h"), []domain.Captured{row}, []domain.Gen{{Schema: "public", Table: "plain", Gen: 2}, {Schema: "*", Table: "*", Gen: 1}})
	if f.bindCall != 3 {
		t.Fatalf("a wildcard gen change must reload, binding queries = %d", f.bindCall)
	}
	now := time.Now().Add(6 * time.Second)
	f.e.d.Now = func() time.Time { return now }
	f.e.Dispatch(WithHost(context.Background(), "h"), []domain.Captured{row}, []domain.Gen{{Schema: "public", Table: "plain", Gen: 2}, {Schema: "*", Table: "*", Gen: 1}})
	if f.bindCall != 4 {
		t.Fatalf("lease cache ttl is 5s, binding queries = %d", f.bindCall)
	}
	f.e.Dispatch(WithHost(context.Background(), "h"), []domain.Captured{row}, nil)
	f.e.Dispatch(WithHost(context.Background(), "h"), []domain.Captured{row}, nil)
	if f.bindCall != 6 {
		t.Fatalf("no gens means no caching, binding queries = %d", f.bindCall)
	}
}

func TestBindingCacheTTLHonoured(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "plain"})
	f.e.d.BindingCacheTTL = time.Second
	row := cap2(1, 'I', "plain", msgRow(1), "")
	gens := []domain.Gen{{Schema: "public", Table: "plain", Gen: 2}}
	start := time.Now()
	at := start
	f.e.d.Now = func() time.Time { return at }
	dispatch := func() { f.e.Dispatch(WithHost(context.Background(), "h"), []domain.Captured{row}, gens) }
	dispatch()
	at = start.Add(500 * time.Millisecond)
	dispatch()
	if f.bindCall != 1 {
		t.Fatalf("500ms is inside the 1s ttl, binding queries = %d", f.bindCall)
	}
	at = start.Add(1500 * time.Millisecond)
	dispatch()
	if f.bindCall != 2 {
		t.Fatalf("1.5s is past the ttl, binding queries = %d", f.bindCall)
	}
}

func TestDispatchBindingQueryFailureIsSwallowed(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "plain"})
	f.db.handler = func(sql string, _ []any) ([]map[string]any, error) { return nil, errors.New("db down") }
	f.run(cap2(1, 'I', "plain", msgRow(1), ""))
	if len(f.sent()) != 0 {
		t.Fatal("nothing to send")
	}
}

func TestDispatchEmptyAndNilConfig(t *testing.T) {
	f := newDfix(t)
	f.e.Dispatch(WithHost(context.Background(), "h"), nil, nil)
	f.cfg = nil
	f.run(cap2(1, 'I', "plain", msgRow(1), ""))
	if f.bindCall != 0 {
		t.Fatal("no work expected")
	}
}

func TestDispatchChangesTotalLabelsConfigTablesOnly(t *testing.T) {
	f := newDfix(t)
	f.run(cap2(1, 'I', "plain", msgRow(1), ""), cap2(2, 'U', "plain", msgRow(1), msgRow(1)), cap2(3, 'I', `evil"table`, msgRow(1), ""))
	var prom strings.Builder
	f.e.d.Metrics.WriteProm(&prom)
	for _, want := range []string{`table="plain",type="INSERT"} 1`, `table="plain",type="UPDATE"} 1`} {
		if !strings.Contains(prom.String(), want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(prom.String(), "evil") {
		t.Fatal("non config table leaked into labels")
	}
}

func TestDispatchPayloadOrderPerRecipient(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "plain"})
	f.run(cap2(1, 'I', "plain", msgRow(1), ""), cap2(2, 'U', "plain", msgRow(1), msgRow(1)), cap2(3, 'D', "plain", "", msgRow(1)))
	var types []string
	for _, m := range f.sent() {
		types = append(types, m.data["type"].(string))
	}
	if strings.Join(types, ",") != "INSERT,UPDATE,DELETE" {
		t.Fatalf("order %v", types)
	}
}

func TestDispatchStampsMissingTimestamp(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "plain"})
	c := cap2(1, 'I', "plain", msgRow(1), "")
	c.TS = time.Time{}
	f.run(c)
	s := f.sent()
	if len(s) != 1 || strings.HasPrefix(s[0].data["commit_timestamp"].(string), "0001") {
		t.Fatalf("%+v", s)
	}
}

func TestDispatchCacheSkippedWithoutHost(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "plain"})
	row := cap2(1, 'I', "plain", msgRow(1), "")
	f.e.Dispatch(context.Background(), []domain.Captured{row}, gens("plain"))
	f.e.Dispatch(context.Background(), []domain.Captured{row}, gens("plain"))
	if f.bindCall != 2 || len(f.e.disp.bindings) != 0 {
		t.Fatalf("empty host must not use the cache: queries=%d entries=%d", f.bindCall, len(f.e.disp.bindings))
	}
}

func TestDispatchCacheIsolatedPerHost(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", id: 1, table: "plain"})
	row := cap2(1, 'I', "plain", msgRow(1), "")
	for _, h := range []string{"a.example", "b.example", "a.example", "b.example"} {
		f.e.Dispatch(WithHost(context.Background(), h), []domain.Captured{row}, gens("plain"))
	}
	if f.bindCall != 2 {
		t.Fatalf("each host loads once, queries = %d", f.bindCall)
	}
	f.bind = nil
	f.e.Dispatch(WithHost(context.Background(), "a.example"), []domain.Captured{row}, gens("plain"))
	f.sender.batches = nil
	f.e.Dispatch(WithHost(context.Background(), "c.example"), []domain.Captured{row}, gens("plain"))
	if len(f.sent()) != 0 || f.bindCall != 3 {
		t.Fatal("a third host must not see another host's cached bindings")
	}
}

func TestDispatchUnsafePKTypeDeniedAndLoggedOnce(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", user: testUA, id: 1})
	var logs strings.Builder
	f.e.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	m := f.cfg.Tables["messages"]
	m.Fields = []domain.Field{{Name: "id", Type: `weird"type`, PrimaryKey: true}, {Name: "body", Type: "text"}}
	f.cfg.Tables["messages"] = m
	f.run(cap2(1, 'I', "messages", msgRow(1), ""))
	f.run(cap2(2, 'I', "messages", msgRow(1), ""))
	if len(f.sent()) != 0 {
		t.Fatal("unprobeable pk must fail closed")
	}
	if n := strings.Count(logs.String(), "unsupported primary key type"); n != 1 || !strings.Contains(logs.String(), "messages") {
		t.Fatalf("want one warning naming the table, got %d: %s", n, logs.String())
	}
}

func TestDispatchHoldsNoTxWhileSending(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", user: testUA, id: 1})
	open := -1
	f.sender.onSend = func() {
		f.db.mu.Lock()
		open = f.db.begins - f.db.commits - f.db.rollbacks
		f.db.mu.Unlock()
	}
	f.run(cap2(1, 'I', "messages", msgRow(1), ""))
	if f.db.batches != 1 {
		t.Fatal("setup: the rls batch must have opened a tx")
	}
	if open != 0 {
		t.Fatalf("%d tx still open during the HTTP fan-out", open)
	}
}

type gateDisp struct {
	next            domain.Dispatcher
	started, unlock chan struct{}
	once            sync.Once
}

func (g *gateDisp) Dispatch(ctx context.Context, rows []domain.Captured, gens []domain.Gen) {
	g.once.Do(func() { close(g.started); <-g.unlock })
	g.next.Dispatch(ctx, rows, gens)
}

func TestAsyncCoalescingKeepsWireOrderAcrossTxs(t *testing.T) {
	f := newDfix(t, bnd2{conn: "c1", topic: "realtime:a", id: 1})
	base := f.db.handler
	f.db.handler = func(sql string, args []any) ([]map[string]any, error) {
		if sql == sqlRecipients {
			return []map[string]any{{"topic": "realtime:room", "private": false, "conn_id": "c1", "join_ref": "j-c1", "gateway_id": "gw1", "url": "http://gw1"}}, nil
		}
		return base(sql, args)
	}
	gate := &gateDisp{next: f.e, started: make(chan struct{}), unlock: make(chan struct{})}
	a := NewAsyncDispatcher(gate, AsyncOptions{Workers: 1, Queue: 16, Batch: 500, Limit: f.e.MaxChangesPerTx, Timeout: time.Second, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Metrics: realtime.NewMetrics()})
	ctx := WithHost(context.Background(), "h")
	a.Dispatch(ctx, []domain.Captured{cap2(1, 'I', "plain", msgRow(9), "")}, gens("plain"))
	<-gate.started
	over := cap2(3, 'I', "messages", msgRow(3), "")
	over.Total = 5000
	bc := domain.Captured{Seq: 4, Kind: 'B', Schema: "realtime", Table: "messages", New: json.RawMessage(`{"id":"i1","topic":"room","event":"bc","private":false,"payload":1,"binary_payload":null}`)}
	a.Dispatch(ctx, []domain.Captured{cap2(2, 'I', "messages", msgRow(2), "")}, gens("messages"))
	a.Dispatch(ctx, []domain.Captured{over}, gens("messages"))
	a.Dispatch(ctx, []domain.Captured{bc}, nil)
	close(gate.unlock)
	cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Close(cctx); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, m := range f.sent() {
		order = append(order, m.event)
	}
	if got := strings.Join(order, ","); got != "postgres_changes,system,broadcast" {
		t.Fatalf("local events %s", got)
	}
}
