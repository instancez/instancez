//go:build integration

package app_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/testutil/dbboot"
)

const rtUser = "11111111-1111-1111-1111-111111111111"

var (
	rtAnon    = domain.Session{Role: "anon"}
	rtAuthed  = domain.Session{Role: "authenticated", UserID: rtUser, IsAuthenticated: true}
	rtService = domain.Session{Role: "service_role"}
)

func rtConfig(policies ...domain.RealtimePolicy) *domain.Config {
	return &domain.Config{Version: 1, Auth: &domain.Auth{}, Realtime: &domain.Realtime{Policies: policies}}
}

func rtSetup(t *testing.T, cfg *domain.Config) (domain.OwnerDB, domain.RequestDB) {
	t.Helper()
	owner, req := dbboot.StartContainer(t)
	if err := app.NewMigrator(owner).Apply(context.Background(), cfg); err != nil {
		t.Fatalf("apply: %v", err)
	}
	return owner, req
}

func rtBegin(t *testing.T, req domain.RequestDB, s domain.Session) domain.Tx {
	t.Helper()
	ctx, err := req.WithRLS(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := req.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

func rtAuthorize(t *testing.T, req domain.RequestDB, s domain.Session, topic string, read, write []string) (string, string) {
	t.Helper()
	tx := rtBegin(t, req, s)
	row, err := tx.QueryRow(context.Background(),
		`SELECT read_ok::text AS r, write_ok::text AS w FROM realtime.authorize($1, $2::text[], $3::text[])`, topic, read, write)
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	if err := tx.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(row["r"]), fmt.Sprint(row["w"])
}

func utcDay(offset int) string {
	return time.Now().UTC().AddDate(0, 0, offset).Format("2006_01_02")
}

func partitionExists(t *testing.T, db domain.OwnerDB, day string) bool {
	t.Helper()
	row, err := db.QueryRow(context.Background(), `SELECT to_regclass('realtime.messages_' || $1) IS NOT NULL AS ok`, day)
	if err != nil {
		t.Fatal(err)
	}
	return row["ok"] == true
}

func TestRealtimeSchemaApplies(t *testing.T) {
	owner, _ := rtSetup(t, &domain.Config{Version: 1})
	ctx := context.Background()
	m := app.NewMigrator(owner)
	p := domain.RealtimePolicy{Operations: []string{"select"}, Using: "true"}
	for i, cfg := range []*domain.Config{rtConfig(p), rtConfig(p, p), rtConfig()} {
		if err := m.Apply(ctx, cfg); err != nil {
			t.Fatalf("reapply %d: %v", i, err)
		}
	}
	if err := m.ProvisionIdempotent(ctx, rtConfig(p)); err != nil {
		t.Fatalf("provision idempotent: %v", err)
	}
	if err := m.Harden(ctx, rtConfig(p)); err != nil {
		t.Fatalf("harden: %v", err)
	}
	for _, tbl := range []string{"gateways", "subscriptions", "bindings", "binding_gen", "presence", "messages"} {
		row, err := owner.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL AS ok`, "realtime."+tbl)
		if err != nil || row["ok"] != true {
			t.Errorf("realtime.%s missing (%v)", tbl, err)
		}
	}
}

func TestMaintainCreatesAndDrops(t *testing.T) {
	owner, _ := rtSetup(t, rtConfig())
	ctx := context.Background()
	for _, off := range []int{-4, -3} {
		d := time.Now().UTC().AddDate(0, 0, off)
		_, err := owner.Exec(ctx, fmt.Sprintf(
			`CREATE TABLE realtime.messages_%s PARTITION OF realtime.messages FOR VALUES FROM ('%s') TO ('%s')`,
			utcDay(off), d.Format("2006-01-02"), d.AddDate(0, 0, 1).Format("2006-01-02")))
		if err != nil {
			t.Fatalf("seed partition %d: %v", off, err)
		}
	}
	if _, err := owner.Exec(ctx, fmt.Sprintf(`INSERT INTO realtime.messages (topic, extension, inserted_at) VALUES ('t','broadcast', '%s 12:00')`,
		time.Now().UTC().AddDate(0, 0, -4).Format("2006-01-02"))); err != nil {
		t.Fatalf("seed row: %v", err)
	}
	if _, err := owner.Exec(ctx, `SELECT realtime.maintain()`); err != nil {
		t.Fatalf("maintain: %v", err)
	}
	for off := -1; off <= 3; off++ {
		if !partitionExists(t, owner, utcDay(off)) {
			t.Errorf("partition for day %+d missing", off)
		}
	}
	if partitionExists(t, owner, utcDay(-4)) {
		t.Error("partition bounded 4 days ago must be dropped")
	}
	if !partitionExists(t, owner, utcDay(-3)) {
		t.Error("partition inside the 72h window must stay")
	}
	if _, err := owner.Exec(ctx, `SELECT realtime.maintain()`); err != nil {
		t.Fatalf("maintain is not idempotent: %v", err)
	}
	row, err := owner.QueryRow(ctx, `SELECT count(*) AS n FROM realtime.messages`)
	if err != nil || fmt.Sprint(row["n"]) != "0" {
		t.Errorf("dropped partition must take its rows, got %v %v", row, err)
	}
}

func TestEnsurePartitionConcurrent(t *testing.T) {
	owner, _ := rtSetup(t, rtConfig())
	ctx := context.Background()
	const q = `SELECT realtime._ensure_partition(timezone('utc', now()) + interval '10 days')`
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := owner.Exec(ctx, q); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent ensure: %v", err)
	}
	row, err := owner.QueryRow(ctx, `SELECT count(*) AS n FROM pg_inherits WHERE inhparent = 'realtime.messages'::regclass AND inhrelid::regclass::text = 'realtime.messages_' || $1`, utcDay(10))
	if err != nil || fmt.Sprint(row["n"]) != "1" {
		t.Fatalf("want exactly one partition, got %v %v", row, err)
	}
}

func TestEnsurePartitionRejectsFarTimestamps(t *testing.T) {
	owner, _ := rtSetup(t, rtConfig())
	for _, iv := range []string{"90 days", "-90 days"} {
		_, err := owner.Exec(context.Background(), `SELECT realtime._ensure_partition(timezone('utc', now()) + $1::interval)`, iv)
		if err == nil || !strings.Contains(err.Error(), "out of range") {
			t.Errorf("%s: want out of range error, got %v", iv, err)
		}
	}
}

func TestAuthorizeReadWrite(t *testing.T) {
	sel := domain.RealtimePolicy{Operations: []string{"select"}, Using: "realtime.topic() = 'room:1' AND auth.role() = 'authenticated'"}
	ins := domain.RealtimePolicy{Operations: []string{"insert"}, WithCheck: "realtime.topic() = 'room:1' AND auth.role() = 'authenticated'"}
	persist := domain.RealtimePolicy{Operations: []string{"insert"}, Extensions: []string{"persistence"}, WithCheck: "true"}
	read, write := []string{"broadcast", "presence"}, []string{"broadcast", "presence", "persistence"}
	cases := []struct {
		name     string
		policies []domain.RealtimePolicy
		session  domain.Session
		topic    string
		wantR    string
		wantW    string
	}{
		{"none", nil, rtAuthed, "room:1", "{f,f}", "{f,f,f}"},
		{"select only", []domain.RealtimePolicy{sel}, rtAuthed, "room:1", "{t,t}", "{f,f,f}"},
		{"insert only", []domain.RealtimePolicy{ins}, rtAuthed, "room:1", "{f,f}", "{t,t,f}"},
		{"insert with persistence", []domain.RealtimePolicy{persist}, rtAuthed, "room:1", "{f,f}", "{f,f,t}"},
		{"both", []domain.RealtimePolicy{sel, ins}, rtAuthed, "room:1", "{t,t}", "{t,t,f}"},
		{"topic mismatch", []domain.RealtimePolicy{sel, ins}, rtAuthed, "room:2", "{f,f}", "{f,f,f}"},
		{"anon denied", []domain.RealtimePolicy{sel, ins}, rtAnon, "room:1", "{f,f}", "{f,f,f}"},
		{"unicode topic", []domain.RealtimePolicy{sel, ins}, rtAuthed, "room:é‍", "{f,f}", "{f,f,f}"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, req := rtSetup(t, rtConfig(c.policies...))
			r, w := rtAuthorize(t, req, c.session, c.topic, read, write)
			if r != c.wantR || w != c.wantW {
				t.Errorf("got read=%s write=%s, want read=%s write=%s", r, w, c.wantR, c.wantW)
			}
		})
	}
}

func TestAuthorizeEmptyAndRestrictive(t *testing.T) {
	allow := domain.RealtimePolicy{Operations: []string{"select", "insert"}, Using: "true", WithCheck: "true"}
	deny := domain.RealtimePolicy{Operations: []string{"select", "insert"}, Using: "false", WithCheck: "false", Type: "restrictive"}
	_, req := rtSetup(t, rtConfig(allow, deny))
	if r, w := rtAuthorize(t, req, rtAuthed, "room:1", []string{"broadcast"}, []string{"broadcast"}); r != "{f}" || w != "{f}" {
		t.Errorf("restrictive must veto, got %s %s", r, w)
	}
	if r, w := rtAuthorize(t, req, rtAuthed, "room:1", nil, nil); r != "{}" || w != "{}" {
		t.Errorf("empty probes, got %s %s", r, w)
	}
}

func TestAuthorizePresenceVsBroadcastExtensions(t *testing.T) {
	_, req := rtSetup(t, rtConfig(
		domain.RealtimePolicy{Operations: []string{"select"}, Extensions: []string{"broadcast"}, Using: "true"},
		domain.RealtimePolicy{Operations: []string{"insert"}, Extensions: []string{"presence"}, WithCheck: "true"},
	))
	r, w := rtAuthorize(t, req, rtAuthed, "room:1", []string{"broadcast", "presence"}, []string{"broadcast", "presence", "persistence"})
	if r != "{t,f}" || w != "{f,t,f}" {
		t.Errorf("extension scoping: got read=%s write=%s", r, w)
	}
}

func TestAuthorizeDefaultExtensionsExcludePersistence(t *testing.T) {
	_, req := rtSetup(t, rtConfig(domain.RealtimePolicy{Operations: []string{"insert"}, WithCheck: "true"}))
	if _, w := rtAuthorize(t, req, rtAuthed, "room:1", nil, []string{"broadcast", "presence", "persistence"}); w != "{t,t,f}" {
		t.Errorf("empty extensions = broadcast+presence, got %s", w)
	}
}

func TestAuthorizeRollsBackProbes(t *testing.T) {
	owner, req := rtSetup(t, rtConfig(domain.RealtimePolicy{Operations: []string{"select", "insert"}, Using: "true", WithCheck: "true"}))
	count := func() string {
		row, err := owner.QueryRow(context.Background(), `SELECT count(*) AS n FROM realtime.messages`)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(row["n"])
	}
	before := count()
	r, w := rtAuthorize(t, req, rtAuthed, "room:1", []string{"broadcast"}, []string{"broadcast"})
	if r != "{t}" || w != "{t}" {
		t.Fatalf("probes must succeed first, got %s %s", r, w)
	}
	if after := count(); after != before {
		t.Errorf("probes leaked: %s -> %s", before, after)
	}
}

func TestRealtimeGrants(t *testing.T) {
	_, req := rtSetup(t, rtConfig())
	ctx := context.Background()
	for _, tbl := range []string{"gateways", "subscriptions", "bindings", "binding_gen", "presence"} {
		for _, s := range []domain.Session{rtAnon, rtAuthed} {
			tx := rtBegin(t, req, s)
			if _, err := tx.Query(ctx, "SELECT * FROM realtime."+tbl); err == nil {
				t.Errorf("%s must not read realtime.%s", s.Role, tbl)
			}
			_ = tx.Rollback(ctx)
		}
		tx := rtBegin(t, req, rtService)
		if _, err := tx.Query(ctx, "SELECT * FROM realtime."+tbl); err != nil {
			t.Errorf("service_role must read realtime.%s: %v", tbl, err)
		}
		_ = tx.Rollback(ctx)
	}
	for _, s := range []domain.Session{rtAnon, rtAuthed} {
		tx := rtBegin(t, req, s)
		if _, err := tx.Exec(ctx, "SELECT realtime.maintain()"); err == nil {
			t.Errorf("%s must not call maintain()", s.Role)
		}
		_ = tx.Rollback(ctx)
		tx = rtBegin(t, req, s)
		if _, err := tx.Exec(ctx, "DELETE FROM realtime.messages"); err == nil {
			t.Errorf("%s must not delete messages", s.Role)
		}
		_ = tx.Rollback(ctx)
	}
	tx := rtBegin(t, req, rtService)
	if _, err := tx.Exec(ctx, "SELECT realtime.maintain()"); err != nil {
		t.Errorf("service_role maintain: %v", err)
	}
}

func TestRealtimeProbeRowsNeverReplayable(t *testing.T) {
	owner, req := rtSetup(t, rtConfig(domain.RealtimePolicy{Operations: []string{"select"}, Using: "true"}))
	tx := rtBegin(t, req, rtAuthed)
	if _, err := tx.Exec(context.Background(), `SELECT set_config('realtime.probe_ts', timezone('utc', clock_timestamp())::text, true), realtime._probe('room:1', '{broadcast}')`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	row, err := owner.QueryRow(context.Background(), `SELECT count(*) AS n FROM realtime.messages WHERE COALESCE(expires_at, 'infinity') > timezone('utc', now())`)
	if err != nil || fmt.Sprint(row["n"]) != "0" {
		t.Errorf("committed probe rows must be expired and skip_broadcast, got %v %v", row, err)
	}
}
