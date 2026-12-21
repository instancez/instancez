package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
)

const (
	bcPK  = "inz_publishable_rttest"
	bcSK  = "inz_secret_rttest"
	bcAPI = "/realtime/v1/api/broadcast"
)

type bcEnv struct {
	rd   *RealtimeDeps
	srv  *Server
	km   *app.JWTKeyManager
	mu   sync.Mutex
	auth int
	recp int
	ins  []any
	ttls []any

	writeOK, persistOK bool
	authErr            error
	sweeps             int
	unknown            []string
	tx                 *stubTx
}

type bcOpts struct {
	mps       int
	maxBytes  string
	noPublic  bool
	writeOK   bool
	persistOK bool
	beginErr  error
	inline    bool
}

func newBcEnv(t *testing.T, o bcOpts) *bcEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	t.Setenv("INSTANCEZ_PUBLISHABLE_KEY", bcPK)
	t.Setenv("INSTANCEZ_SECRET_KEY", bcSK)
	rt := &domain.Realtime{}
	if o.mps > 0 {
		rt.Limits.MessagesPerSecond = &o.mps
	}
	if o.maxBytes != "" {
		rt.Limits.MaxPayload = &o.maxBytes
	}
	if o.noPublic {
		f := false
		rt.PublicChannels = &f
	}
	cfg := &domain.Config{Version: 1, Auth: &domain.Auth{}, Realtime: rt}
	e := &bcEnv{km: stubKeys(t), writeOK: o.writeOK, persistOK: o.persistOK}
	tx := &stubTx{
		queryRowFn: func(_ context.Context, q string, args ...any) (map[string]any, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			switch {
			case strings.Contains(q, "realtime.authorize"):
				e.auth++
				if e.authErr != nil {
					return nil, e.authErr
				}
				return map[string]any{"read_ok": []any{}, "write_ok": []any{e.writeOK, e.persistOK}}, nil
			case strings.Contains(q, "INSERT INTO realtime.messages"):
				e.ins = append(e.ins, args[0])
				e.ttls = append(e.ttls, args[5])
				return map[string]any{"id": "00000000-0000-0000-0000-0000000000aa"}, nil
			}
			e.noteSQL(q)
			return nil, nil
		},
		queryFn: func(_ context.Context, q string, _ ...any) ([]map[string]any, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			switch {
			case strings.Contains(q, "g.id IS NULL"):
				e.sweeps++
				return nil, nil
			case strings.Contains(q, "DELETE FROM realtime.gateways"):
				return nil, nil
			case strings.Contains(q, "realtime.subscriptions s"):
				e.recp++
				return nil, nil
			}
			e.noteSQL(q)
			return nil, nil
		},
		execFn: func(_ context.Context, q string, _ ...any) (int64, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.noteSQL(q)
			return 0, nil
		},
	}
	e.tx = tx
	db := domain.RequestDB{Database: &stubDB{beginFn: func(context.Context) (domain.Tx, error) { return tx, o.beginErr }}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	env := map[string]string{}
	if o.inline {
		env["AWS_LAMBDA_FUNCTION_NAME"] = "fn"
	}
	rd, err := newRTFromEnv(env, db, e.km, func() *domain.Config { return cfg }, logger)
	if err != nil {
		t.Fatal(err)
	}
	e.rd = rd
	e.srv = NewServer(ServerDeps{Config: cfg, DB: db, Logger: logger, DashboardMode: DashboardDisabled, JWTKeys: e.km, Realtime: rd})
	t.Cleanup(func() { e.checkSQL(t) })
	t.Cleanup(func() { _ = e.srv.Shutdown(context.Background()) })
	return e
}

func (e *bcEnv) checkSQL(t testing.TB) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.unknown) > 0 {
		t.Errorf("unrecognised SQL: %q", e.unknown)
	}
}

type recordingT struct {
	testing.TB
	errs []string
}

func (r *recordingT) Errorf(f string, a ...any) { r.errs = append(r.errs, fmt.Sprintf(f, a...)) }

func TestStubTxFailsOnUnrecognisedSQL(t *testing.T) {
	ctx := context.Background()
	e := newBcEnv(t, bcOpts{})
	rec := &recordingT{TB: t}
	e.checkSQL(rec)
	if len(rec.errs) != 0 {
		t.Fatalf("clean env reported %q", rec.errs)
	}
	_, _ = e.tx.Query(ctx, "SELECT 1")
	_, _ = e.tx.QueryRow(ctx, "SELECT 2")
	_, _ = e.tx.Exec(ctx, "DELETE FROM x")
	_, _ = e.tx.QueryRow(ctx, "SELECT realtime.authorize(1)")
	rec = &recordingT{TB: t}
	e.checkSQL(rec)
	if len(rec.errs) != 1 || !strings.Contains(rec.errs[0], "SELECT 1") || !strings.Contains(rec.errs[0], "SELECT 2") || !strings.Contains(rec.errs[0], "DELETE FROM x") || strings.Contains(rec.errs[0], "authorize") {
		t.Fatalf("errs = %q", rec.errs)
	}
	e.mu.Lock()
	e.unknown = nil
	e.mu.Unlock()
}

func (e *bcEnv) noteSQL(q string) {
	if !strings.Contains(q, "realtime._ensure_partition") {
		e.unknown = append(e.unknown, q)
	}
}

func (e *bcEnv) do(t *testing.T, path, ctype, body string, hdr map[string]string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Host = "app.test"
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func pkHdr() map[string]string { return map[string]string{"apikey": bcPK} }

func batchOf(n int, topic string, private bool) string {
	one := fmt.Sprintf(`{"topic":%q,"event":"e","payload":{"a":1},"private":%t}`, topic, private)
	return `{"messages":[` + strings.TrimSuffix(strings.Repeat(one+",", n), ",") + `]}`
}

func TestBatchBodyValidation(t *testing.T) {
	cases := []struct {
		name, body string
		want       int
	}{
		{"one valid", batchOf(1, "r", false), 202},
		{"100 valid", batchOf(100, "r", false), 202},
		{"101 too many", batchOf(101, "r", false), 429},
		{"empty body", ``, 422},
		{"bad json", `{`, 422},
		{"no messages key", `{}`, 422},
		{"messages null", `{"messages":null}`, 422},
		{"messages empty", `{"messages":[]}`, 422},
		{"messages not array", `{"messages":{}}`, 422},
		{"payload string", `{"messages":[{"topic":"r","event":"e","payload":"x"}]}`, 422},
		{"payload array", `{"messages":[{"topic":"r","event":"e","payload":[1]}]}`, 422},
		{"payload null", `{"messages":[{"topic":"r","event":"e","payload":null}]}`, 422},
		{"payload missing", `{"messages":[{"topic":"r","event":"e"}]}`, 422},
		{"topic missing", `{"messages":[{"event":"e","payload":{}}]}`, 422},
		{"topic empty", `{"messages":[{"topic":"","event":"e","payload":{}}]}`, 422},
		{"event missing", `{"messages":[{"topic":"r","payload":{}}]}`, 422},
		{"event empty", `{"messages":[{"topic":"r","event":"","payload":{}}]}`, 422},
		{"event too long", `{"messages":[{"topic":"r","event":"` + strings.Repeat("e", 256) + `","payload":{}}]}`, 422},
		{"topic wrong type", `{"messages":[{"topic":1,"event":"e","payload":{}}]}`, 422},
		{"unicode ok", `{"messages":[{"topic":"房間","event":"é","payload":{"k":"日本"}}]}`, 202},
		{"id ignored", `{"messages":[{"id":"x","topic":"r","event":"e","payload":{}}]}`, 202},
		{"one bad of many", `{"messages":[{"topic":"r","event":"e","payload":{}},{"topic":"r","payload":{}}]}`, 422},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newBcEnv(t, bcOpts{})
			code, body := e.do(t, bcAPI, "application/json", c.body, pkHdr())
			if code != c.want {
				t.Fatalf("%s: got %d %s, want %d", c.name, code, body, c.want)
			}
			if code == 202 && body != "" {
				t.Fatalf("202 body = %q, want empty", body)
			}
			if code == 422 && !strings.Contains(body, `"errors"`) {
				t.Fatalf("422 body = %s, want errors object", body)
			}
		})
	}
}

func TestSingleContentTypes(t *testing.T) {
	cases := []struct {
		name, ctype, body string
		want              int
	}{
		{"json object", "application/json", `{"a":1}`, 202},
		{"json scalar", "application/json", `5`, 202},
		{"json array", "application/json", `[1,2]`, 202},
		{"json charset", "application/json; charset=utf-8", `{"a":1}`, 202},
		{"octet stream", "application/octet-stream", "\x00\x01\x02", 202},
		{"text plain", "text/plain", "hi", 415},
		{"no content type", "", `{"a":1}`, 415},
		{"form", "application/x-www-form-urlencoded", "a=1", 415},
		{"json empty", "application/json", ``, 422},
		{"octet empty", "application/octet-stream", ``, 422},
		{"json invalid", "application/json", `{"a":`, 422},
		{"json NaN", "application/json", `{"a":NaN}`, 422},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newBcEnv(t, bcOpts{})
			code, body := e.do(t, bcAPI+"/room/events/ping", c.ctype, c.body, pkHdr())
			if code != c.want {
				t.Fatalf("got %d %s, want %d", code, body, c.want)
			}
			if c.want == 415 && !strings.Contains(body, "Unsupported content type") {
				t.Fatalf("415 body = %s", body)
			}
		})
	}
}

func TestSinglePathParams(t *testing.T) {
	e := newBcEnv(t, bcOpts{})
	for name, tc := range map[string]struct {
		path string
		want int
	}{
		"encoded slash topic": {bcAPI + "/room%2F1/events/ping", 202},
		"encoded unicode":     {bcAPI + "/%E6%88%BF/events/%C3%A9", 202},
		"long topic":          {bcAPI + "/" + strings.Repeat("t", 256) + "/events/e", 422},
		"long event":          {bcAPI + "/t/events/" + strings.Repeat("e", 256), 422},
		"max topic":           {bcAPI + "/" + strings.Repeat("t", 255) + "/events/e", 202},
		"empty event":         {bcAPI + "/t/events/", 422},
		"missing events seg":  {bcAPI + "/t/other/e", 404},
		"extra segment":       {bcAPI + "/t/events/e/x", 404},
	} {
		if code, body := e.do(t, tc.path, "application/json", `{"a":1}`, pkHdr()); code != tc.want {
			t.Errorf("%s: got %d %s, want %d", name, code, body, tc.want)
		}
	}
}

func TestRESTStatusCodes(t *testing.T) {
	good := batchOf(1, "r", false)
	userTok := func(e *bcEnv, exp time.Time) string {
		return signToken(t, e.km, jwt.MapClaims{"sub": "u1", "role": "authenticated", "exp": exp.Unix()})
	}
	t.Run("401 no apikey", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{})
		code, body := e.do(t, bcAPI, "application/json", good, nil)
		if code != 401 || !strings.Contains(body, `"message":"Unauthorized"`) {
			t.Fatalf("got %d %s", code, body)
		}
	})
	t.Run("401 bad apikey", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{})
		if code, _ := e.do(t, bcAPI, "application/json", good, map[string]string{"apikey": "nope"}); code != 401 {
			t.Fatalf("got %d", code)
		}
	})
	t.Run("401 garbage bearer never falls back to anon", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{})
		if code, _ := e.do(t, bcAPI, "application/json", good, map[string]string{"apikey": bcPK, "Authorization": "Bearer junk"}); code != 401 {
			t.Fatalf("got %d", code)
		}
	})
	t.Run("401 padded bearer is not trimmed", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{})
		tok := userTok(e, time.Now().Add(time.Hour))
		for _, v := range []string{"Bearer  " + tok, "Bearer " + tok + " ", "Bearer  " + bcPK, "Bearer \t" + tok} {
			if code, _ := e.do(t, bcAPI, "application/json", good, map[string]string{"apikey": bcPK, "Authorization": v}); code != 401 {
				t.Errorf("%q: got %d", v, code)
			}
		}
	})
	t.Run("401 expired bearer", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{})
		tok := userTok(e, time.Now().Add(-time.Hour))
		if code, _ := e.do(t, bcAPI, "application/json", good, map[string]string{"apikey": bcPK, "Authorization": "Bearer " + tok}); code != 401 {
			t.Fatalf("got %d", code)
		}
	})
	t.Run("202 valid bearer, publishable echoed bearer, secret key", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{})
		tok := userTok(e, time.Now().Add(time.Hour))
		for name, h := range map[string]map[string]string{
			"user":   {"apikey": bcPK, "Authorization": "Bearer " + tok},
			"echoed": {"apikey": bcPK, "Authorization": "Bearer " + bcPK},
			"secret": {"apikey": bcSK},
		} {
			if code, body := e.do(t, bcAPI, "application/json", good, h); code != 202 {
				t.Errorf("%s: got %d %s", name, code, body)
			}
		}
	})
	t.Run("503 when begin fails", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{beginErr: errors.New("down")})
		code, body := e.do(t, bcAPI+"/r/events/e?private=true", "application/json", `{}`, pkHdr())
		if code != 503 || !strings.Contains(body, msgDBDown) {
			t.Fatalf("got %d %s", code, body)
		}
	})
	t.Run("401 on single route too", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{})
		if code, _ := e.do(t, bcAPI+"/r/events/e", "application/json", `{}`, nil); code != 401 {
			t.Fatalf("got %d", code)
		}
	})
	t.Run("422 bad ttl", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{writeOK: true, persistOK: true})
		for _, q := range []string{"persist%5Bttl%5D=0", "persist%5Bttl%5D=259201", "persist%5Bttl%5D=abc", "persist%5Bttl%5D=-5", "persist%5Bttl%5D=1.5", "persist%5Bttl%5D=", "persist=maybe"} {
			code, body := e.do(t, bcAPI+"/r/events/e?private=true&"+q, "application/json", `{}`, pkHdr())
			if code != 422 || !strings.Contains(body, `{"message":"persist ttl must be a positive integer of seconds from 1 to 259200"}`) {
				t.Errorf("%s: got %d %s", q, code, body)
			}
		}
	})
	t.Run("403 single private denied", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{writeOK: false})
		code, body := e.do(t, bcAPI+"/r/events/e?private=true", "application/json", `{}`, pkHdr())
		if code != 403 || body != `{"message":"Unauthorized"}` {
			t.Fatalf("got %d %s", code, body)
		}
	})
	t.Run("503 db down", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{writeOK: true})
		e.authErr = errors.New("connection refused")
		code, body := e.do(t, bcAPI+"/r/events/e?private=true", "application/json", `{}`, pkHdr())
		if code != 503 || !strings.Contains(body, "Realtime was unable to connect to the project database") {
			t.Fatalf("got %d %s", code, body)
		}
		if strings.Contains(body, "refused") {
			t.Fatalf("leaks db error: %s", body)
		}
	})
	t.Run("429 rate limit then recovers next second", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{mps: 3})
		now := time.Unix(1000, 0)
		e.rd.restRate.now = func() time.Time { return now }
		for i := 0; i < 3; i++ {
			if code, _ := e.do(t, bcAPI+"/r/events/e", "application/json", `{}`, pkHdr()); code != 202 {
				t.Fatalf("msg %d: %d", i, code)
			}
		}
		code, body := e.do(t, bcAPI+"/r/events/e", "application/json", `{}`, pkHdr())
		if code != 429 || body != `{"message":"You have exceeded your rate limit"}` {
			t.Fatalf("got %d %s", code, body)
		}
		now = now.Add(time.Second)
		if code, _ := e.do(t, bcAPI+"/r/events/e", "application/json", `{}`, pkHdr()); code != 202 {
			t.Fatalf("after window: %d", code)
		}
	})
	t.Run("429 batch counts against this second", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{mps: 5})
		e.rd.restRate.now = func() time.Time { return time.Unix(1000, 0) }
		if code, _ := e.do(t, bcAPI, "application/json", batchOf(3, "r", false), pkHdr()); code != 202 {
			t.Fatalf("first batch: %d", code)
		}
		code, body := e.do(t, bcAPI, "application/json", batchOf(3, "r", false), pkHdr())
		if code != 429 || body != `{"message":"Too many messages to broadcast, please reduce the batch size"}` {
			t.Fatalf("got %d %s", code, body)
		}
		if code, _ := e.do(t, bcAPI, "application/json", batchOf(2, "r", false), pkHdr()); code != 202 {
			t.Fatalf("fits remaining: %d", code)
		}
	})
	t.Run("rejected requests do not burn the budget", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{mps: 2})
		e.rd.restRate.now = func() time.Time { return time.Unix(1000, 0) }
		for i := 0; i < 5; i++ {
			e.do(t, bcAPI, "application/json", `{}`, pkHdr())
			e.do(t, bcAPI, "application/json", good, nil)
		}
		if code, _ := e.do(t, bcAPI, "application/json", batchOf(2, "r", false), pkHdr()); code != 202 {
			t.Fatalf("budget burned by invalid requests: %d", code)
		}
	})
}

func TestPublicChannelsFalse403(t *testing.T) {
	e := newBcEnv(t, bcOpts{noPublic: true, writeOK: true})
	want := `{"message":"This project only allows private channels"}`
	if code, body := e.do(t, bcAPI, "application/json", batchOf(1, "r", false), pkHdr()); code != 403 || body != want {
		t.Fatalf("batch public: %d %s", code, body)
	}
	mixed := `{"messages":[{"topic":"a","event":"e","payload":{},"private":true},{"topic":"b","event":"e","payload":{}}]}`
	if code, _ := e.do(t, bcAPI, "application/json", mixed, pkHdr()); code != 403 {
		t.Fatalf("mixed batch: %d", code)
	}
	if code, body := e.do(t, bcAPI+"/r/events/e", "application/json", `{}`, pkHdr()); code != 403 || body != want {
		t.Fatalf("single public: %d %s", code, body)
	}
	if code, body := e.do(t, bcAPI+"/r/events/e?private=true", "application/json", `{}`, pkHdr()); code != 202 {
		t.Fatalf("single private: %d %s", code, body)
	}
}

func TestRegressionPrivateDeniedBatchStill202(t *testing.T) {
	e := newBcEnv(t, bcOpts{writeOK: false})
	if code, body := e.do(t, bcAPI, "application/json", batchOf(3, "r", true), pkHdr()); code != 202 || body != "" {
		t.Fatalf("got %d %q", code, body)
	}
	if e.recp != 0 {
		t.Fatalf("denied batch queried recipients %d times", e.recp)
	}
}

func TestRegressionOversizeREST422NotPayloadTooLarge(t *testing.T) {
	e := newBcEnv(t, bcOpts{maxBytes: "1KB"})
	big := strings.Repeat("x", 2000)
	want := "Payload size exceeds tenant limit"
	code, body := e.do(t, bcAPI+"/r/events/e", "application/json", `{"k":"`+big+`"}`, pkHdr())
	if code != 422 || !strings.Contains(body, want) {
		t.Fatalf("single json: %d %s", code, body)
	}
	if code, body = e.do(t, bcAPI+"/r/events/e", "application/octet-stream", big, pkHdr()); code != 422 || !strings.Contains(body, want) {
		t.Fatalf("single bin: %d %s", code, body)
	}
	batch := `{"messages":[{"topic":"r","event":"e","payload":{"k":"` + big + `"}}]}`
	if code, body = e.do(t, bcAPI, "application/json", batch, pkHdr()); code != 422 || !strings.Contains(body, want) {
		t.Fatalf("batch: %d %s", code, body)
	}
	huge := `{"k":"` + strings.Repeat("x", 200<<10) + `"}`
	if code, body = e.do(t, bcAPI+"/r/events/e", "application/json", huge, pkHdr()); code != 422 || !strings.Contains(body, want) {
		t.Fatalf("body past cap: %d %.80s", code, body)
	}
	if code, body = e.do(t, bcAPI, "application/json", `{"messages":[{"topic":"r","event":"e","payload":{"k":"`+strings.Repeat("x", 200<<10)+`"}}]}`, pkHdr()); code != 422 || !strings.Contains(body, want) {
		t.Fatalf("batch past cap: %d %.80s", code, body)
	}
	if code, _ = e.do(t, bcAPI+"/r/events/e", "application/json", `{"k":"ok"}`, pkHdr()); code != 202 {
		t.Fatalf("small after oversize: %d", code)
	}
}

func TestBatchRoundTripCount(t *testing.T) {
	e := newBcEnv(t, bcOpts{writeOK: true})
	if code, body := e.do(t, bcAPI, "application/json", batchOf(100, "room", true), pkHdr()); code != 202 {
		t.Fatalf("got %d %s", code, body)
	}
	if e.auth != 1 || e.recp != 1 {
		t.Fatalf("authorize=%d recipients=%d, want 1 and 1", e.auth, e.recp)
	}
	e2 := newBcEnv(t, bcOpts{writeOK: true})
	mixed := `{"messages":[{"topic":"a","event":"e","payload":{},"private":true},{"topic":"b","event":"e","payload":{},"private":true},{"topic":"a","event":"f","payload":{},"private":true},{"topic":"p","event":"e","payload":{}}]}`
	if code, body := e2.do(t, bcAPI, "application/json", mixed, pkHdr()); code != 202 {
		t.Fatalf("got %d %s", code, body)
	}
	if e2.auth != 2 || e2.recp != 1 {
		t.Fatalf("mixed: authorize=%d recipients=%d, want 2 and 1", e2.auth, e2.recp)
	}
}

func TestSinglePersist(t *testing.T) {
	t.Run("private with permission stores with ttl", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{writeOK: true, persistOK: true})
		if code, body := e.do(t, bcAPI+"/r/events/e?private=true&persist%5Bttl%5D=60", "application/json", `{"a":1}`, pkHdr()); code != 202 {
			t.Fatalf("got %d %s", code, body)
		}
		if len(e.ins) != 1 || e.ttls[0] != 60 {
			t.Fatalf("inserts %v ttls %v", e.ins, e.ttls)
		}
		e.do(t, bcAPI+"/r/events/e?private=true&persist=true", "application/json", `{"a":1}`, pkHdr())
		if e.ttls[1] != 259200 {
			t.Fatalf("persist=true ttl = %v", e.ttls[1])
		}
	})
	t.Run("without persistence permission still 202 and not stored", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{writeOK: true, persistOK: false})
		if code, _ := e.do(t, bcAPI+"/r/events/e?private=true&persist=true", "application/json", `{}`, pkHdr()); code != 202 {
			t.Fatalf("got %d", code)
		}
		if len(e.ins) != 0 {
			t.Fatalf("stored without permission: %v", e.ins)
		}
	})
	t.Run("public persist delivered not stored", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{})
		if code, _ := e.do(t, bcAPI+"/r/events/e?persist=true", "application/json", `{}`, pkHdr()); code != 202 {
			t.Fatalf("got %d", code)
		}
		if len(e.ins) != 0 || e.recp != 1 {
			t.Fatalf("inserts %v recipients %d", e.ins, e.recp)
		}
	})
	t.Run("persist=false is ignored", func(t *testing.T) {
		e := newBcEnv(t, bcOpts{writeOK: true, persistOK: true})
		if code, _ := e.do(t, bcAPI+"/r/events/e?private=true&persist=false", "application/json", `{}`, pkHdr()); code != 202 || len(e.ins) != 0 {
			t.Fatalf("got %d inserts %v", code, e.ins)
		}
	})
}

func TestRESTRunsSweep(t *testing.T) {
	endpoints := map[string]string{"batch": batchOf(1, "r", false), "single": `{}`}
	paths := map[string]string{"batch": bcAPI, "single": bcAPI + "/r/events/e"}
	for name, body := range endpoints {
		for _, inline := range []bool{true, false} {
			e := newBcEnv(t, bcOpts{inline: inline})
			e.do(t, paths[name], "application/json", body, pkHdr())
			want := 0
			if inline {
				want = 1
			}
			if e.sweeps != want {
				t.Fatalf("%s inline=%v: sweeps = %d, want %d", name, inline, e.sweeps, want)
			}
		}
	}
}

func TestRESTDisabledIs404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	e := newRTEnv(t, map[string]string{"INSTANCEZ_REALTIME_ENABLED": "false"})
	if code, _ := e.post(t, bcAPI, "app.test", "", batchOf(1, "r", false)); code != 404 {
		t.Fatalf("got %d, want 404", code)
	}
}

func TestBatchBodyCapIsPerMessageWithBoundedTotal(t *testing.T) {
	e := newBcEnv(t, bcOpts{maxBytes: "64KB"})
	msg := func(n int) string {
		return `{"topic":"r","event":"e","payload":{"k":"` + strings.Repeat("x", n) + `"}}`
	}
	five := `{"messages":[` + strings.Join([]string{msg(50 << 10), msg(50 << 10), msg(50 << 10), msg(50 << 10), msg(50 << 10)}, ",") + `]}`
	if code, body := e.do(t, bcAPI, "application/json", five, pkHdr()); code != 202 {
		t.Fatalf("five messages under the per-message cap must pass: %d %.100s", code, body)
	}
	if code, _ := e.do(t, bcAPI, "application/json", `{"messages":[`+msg(70<<10)+`]}`, pkHdr()); code != 422 {
		t.Fatalf("one message over the cap: %d", code)
	}
	small := msg(1 << 10)
	over := `{"messages":[` + strings.TrimSuffix(strings.Repeat(small+",", 6400), ",") + `]}`
	if code, _ := e.do(t, bcAPI, "application/json", over, pkHdr()); code != 422 {
		t.Fatalf("a body past 100 x max_payload must be refused: %d", code)
	}
}

func TestWriteAckStatuses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name, ack, body string
		status          int
	}{
		{"empty", "", "", 202},
		{"persistence_unauthorized", "persistence_unauthorized", "", 202},
		{"unauthorized", "unauthorized", `{"message":"Unauthorized"}`, 403},
		{"persistence_failed", "persistence_failed", `{"message":"Realtime was unable to connect to the project database"}`, 503},
		{"payload_size_exceeded", "payload_size_exceeded", `{"errors":{"payload":["Payload size exceeds tenant limit"]}}`, 422},
		{"unknown ack", "weird", `{"errors":{"payload":["weird"]}}`, 422},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			writeAck(c, tc.ack)
			c.Writer.WriteHeaderNow()
			if rec.Code != tc.status || rec.Body.String() != tc.body {
				t.Fatalf("got %d %q, want %d %q", rec.Code, rec.Body.String(), tc.status, tc.body)
			}
		})
	}
}
