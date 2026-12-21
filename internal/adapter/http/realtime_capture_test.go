package http

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/instancez/instancez/internal/domain"
)

type fakeTx struct {
	domain.Tx
	log      *[]string
	drainErr error
	rows     []domain.Captured
	gens     []domain.Gen
}

func (f *fakeTx) Commit(context.Context) error   { *f.log = append(*f.log, "commit"); return nil }
func (f *fakeTx) Rollback(context.Context) error { *f.log = append(*f.log, "rollback"); return nil }
func (f *fakeTx) DrainCommit(context.Context) ([]domain.Captured, []domain.Gen, error) {
	*f.log = append(*f.log, "drain_commit")
	return f.rows, f.gens, f.drainErr
}

type spyDispatcher struct {
	log   *[]string
	panic bool
	n     int
	host  string
}

func (s *spyDispatcher) Dispatch(_ context.Context, host string, _ []domain.Captured, _ []domain.Gen) {
	s.host = host
	*s.log = append(*s.log, "dispatch")
	s.n++
	if s.panic {
		panic("boom")
	}
}

func commitCase(t *testing.T, rd *RealtimeDeps, tx domain.Tx, capture bool, prefer string) (bool, int) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	c.Set(realtimeDepsKey, rd)
	ctx := context.Background()
	if capture {
		ctx = domain.WithRealtimeCapture(ctx, 10)
	}
	ok := realtimeCommit(c, ctx, tx, prefer)
	return ok, w.Code
}

func TestRealtimeCommit(t *testing.T) {
	row := []domain.Captured{{Seq: 1, Kind: 'I'}}
	cases := []struct {
		name     string
		tx       func(l *[]string) domain.Tx
		capture  bool
		prefer   string
		panicD   bool
		wantOK   bool
		wantCode int
		wantLog  []string
	}{
		{"success dispatches after commit", func(l *[]string) domain.Tx { return &fakeTx{log: l, rows: row} }, true, "", false, true, 200, []string{"drain_commit", "dispatch"}},
		{"empty buffer never dispatches", func(l *[]string) domain.Tx { return &fakeTx{log: l} }, true, "", false, true, 200, []string{"drain_commit"}},
		{"drain failure emits nothing", func(l *[]string) domain.Tx { return &fakeTx{log: l, rows: row, drainErr: errors.New("x")} }, true, "", false, false, 500, []string{"drain_commit"}},
		{"non-constraint drain failure commits without dispatch", func(l *[]string) domain.Tx {
			return &fakeTx{log: l, rows: row, drainErr: &domain.DrainSkipped{Err: errors.New("boom")}}
		}, true, "", false, true, 200, []string{"drain_commit"}},
		{"tx=rollback emits nothing", func(l *[]string) domain.Tx { return &fakeTx{log: l, rows: row} }, true, "rollback", false, true, 200, []string{"rollback"}},
		{"capture off commits plainly", func(l *[]string) domain.Tx { return &fakeTx{log: l, rows: row} }, false, "", false, true, 200, []string{"commit"}},
		{"dispatcher panic keeps write ok", func(l *[]string) domain.Tx { return &fakeTx{log: l, rows: row} }, true, "", true, true, 200, []string{"drain_commit", "dispatch"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var log []string
			rd := &RealtimeDeps{Enabled: true, DispatchTimeout: time.Second, Dispatcher: &spyDispatcher{log: &log, panic: tc.panicD}}
			ok, code := commitCase(t, rd, tc.tx(&log), tc.capture, tc.prefer)
			if ok != tc.wantOK || code != tc.wantCode {
				t.Fatalf("ok=%v code=%d, want %v %d", ok, code, tc.wantOK, tc.wantCode)
			}
			if len(log) != len(tc.wantLog) {
				t.Fatalf("log %v, want %v", log, tc.wantLog)
			}
			for i := range log {
				if log[i] != tc.wantLog[i] {
					t.Fatalf("log %v, want %v", log, tc.wantLog)
				}
			}
		})
	}
}

func TestRealtimeCommitDrainsAndCommitsOnce(t *testing.T) {
	var log []string
	rd := &RealtimeDeps{Enabled: true, DispatchTimeout: time.Second, Dispatcher: &spyDispatcher{log: &log}}
	if ok, _ := commitCase(t, rd, &fakeTx{log: &log, rows: []domain.Captured{{Seq: 1}}}, true, ""); !ok {
		t.Fatal("commit failed")
	}
	drains, commits := 0, 0
	for _, e := range log {
		switch e {
		case "drain_commit":
			drains++
		case "commit":
			commits++
		}
	}
	if drains != 1 || commits != 0 {
		t.Fatalf("drains=%d commits=%d, want 1 and 0 (log %v)", drains, commits, log)
	}
}

func TestRealtimeCommitNilDeps(t *testing.T) {
	var log []string
	ok, _ := commitCase(t, nil, &fakeTx{log: &log, rows: []domain.Captured{{Seq: 1}}}, true, "")
	if !ok {
		t.Fatal("nil deps must still commit")
	}
}

func TestCaptureMaxChanges(t *testing.T) {
	n := 7
	cfg := &domain.Config{}
	custom := &domain.Config{Realtime: &domain.Realtime{Limits: domain.RealtimeLimits{MaxChangesPerTx: &n}}}
	cases := []struct {
		name   string
		rd     *RealtimeDeps
		cfg    *domain.Config
		needed bool
		method string
		want   int
	}{
		{"nil deps", nil, cfg, true, "POST", 0},
		{"disabled", &RealtimeDeps{}, cfg, true, "POST", 0},
		{"not needed", &RealtimeDeps{Enabled: true}, cfg, false, "POST", 0},
		{"needed write", &RealtimeDeps{Enabled: true}, cfg, true, "PATCH", 1000},
		{"get skipped", &RealtimeDeps{Enabled: true}, cfg, true, "GET", 0},
		{"head skipped", &RealtimeDeps{Enabled: true}, cfg, true, "HEAD", 0},
		{"custom cap", &RealtimeDeps{Enabled: true}, custom, true, "DELETE", 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := captureMaxChanges(tc.rd, tc.cfg, tc.needed, tc.method); got != tc.want {
				t.Fatalf("got %d want %d", got, tc.want)
			}
		})
	}
}

func TestNewCaptureNeeds(t *testing.T) {
	rt := domain.Table{Realtime: &domain.TableRealtime{}}
	rpcWith := func(body string) map[string]domain.Function { return map[string]domain.Function{"f": {Body: body}} }
	cases := []struct {
		name      string
		cfg       *domain.Config
		crud, rpc bool
	}{
		{"empty config", &domain.Config{}, false, false},
		{"plain tables and rpc", &domain.Config{Tables: map[string]domain.Table{"a": {}}, RPC: rpcWith("SELECT 1")}, false, false},
		{"realtime table", &domain.Config{Tables: map[string]domain.Table{"a": rt}}, true, true},
		{"rpc calls realtime.send", &domain.Config{RPC: rpcWith("PERFORM realtime.send(x)")}, false, true},
		{"rpc mentions realtime without dot", &domain.Config{RPC: rpcWith("SELECT 'realtime'")}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := newCaptureNeeds(tc.cfg)
			if got.crud != tc.crud || got.rpc != tc.rpc {
				t.Fatalf("crud=%v rpc=%v, want %v %v", got.crud, got.rpc, tc.crud, tc.rpc)
			}
		})
	}
}

func TestAfterCommitOrderAndSweepWithoutRows(t *testing.T) {
	cases := []struct {
		name string
		rows []domain.Captured
		want []string
	}{
		{"rows dispatch then sweep", []domain.Captured{{Seq: 1}}, []string{"drain_commit", "dispatch", "sweep"}},
		{"no rows still sweeps", nil, []string{"drain_commit", "sweep"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var log []string
			gin.SetMode(gin.TestMode)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			rd := sweepingRD(true, func() { log = append(log, "sweep") })
			rd.Dispatcher = &writtenCheckDispatcher{log: &log, c: c, t: t}
			c.Set(realtimeDepsKey, rd)
			ctx := domain.WithRealtimeCapture(context.Background(), 10)
			if !realtimeCommit(c, ctx, &fakeTx{log: &log, rows: tc.rows}, "") {
				t.Fatal("commit failed")
			}
			if len(log) != len(tc.want) {
				t.Fatalf("log %v, want %v", log, tc.want)
			}
			for i := range log {
				if log[i] != tc.want[i] {
					t.Fatalf("log %v, want %v", log, tc.want)
				}
			}
		})
	}
}

type writtenCheckDispatcher struct {
	log *[]string
	c   *gin.Context
	t   *testing.T
}

func (d *writtenCheckDispatcher) Dispatch(context.Context, string, []domain.Captured, []domain.Gen) {
	if d.c.Writer.Written() {
		d.t.Error("response already written before dispatch finished")
	}
	*d.log = append(*d.log, "dispatch")
}

func TestAfterCommitPassesHost(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var log []string
	spy := &spyDispatcher{log: &log}
	rd := &RealtimeDeps{Enabled: true, DispatchTimeout: time.Second, Dispatcher: spy}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	c.Request.Host = "A.example.com:443"
	c.Set(realtimeDepsKey, rd)
	afterCommit(c, []domain.Captured{{Seq: 1, Kind: 'I'}}, nil)
	if spy.host != "a.example.com" {
		t.Fatalf("host = %q", spy.host)
	}
}
