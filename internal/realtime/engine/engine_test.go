package engine

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

const (
	testPK = "pk_test_publishable"
	testSK = "sk_test_secret"
	testUA = "11111111-1111-1111-1111-111111111111"
	testUB = "22222222-2222-2222-2222-222222222222"
)

var (
	keyOnce sync.Once
	rsaKey  *rsa.PrivateKey
)

func testKey(t testing.TB) *rsa.PrivateKey {
	t.Helper()
	keyOnce.Do(func() {
		var err error
		if rsaKey, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
	})
	return rsaKey
}

type txKey struct{}

type fakeDB struct {
	domain.Database
	mu         sync.Mutex
	handler    func(sql string, args []any) ([]map[string]any, error)
	execRows   map[string]int64
	stmts      []string
	roles      []string
	commits    int
	rollbacks  int
	begins     int
	sessions   func(stmts []domain.SessionStmt) ([][]map[string]any, error)
	batches    int
	unknownSQL []string
	beginErr   error
	rlsErr     error
}

func (f *fakeDB) WithRLS(ctx context.Context, s domain.Session) (context.Context, error) {
	if f.rlsErr != nil {
		return ctx, f.rlsErr
	}
	return context.WithValue(ctx, txKey{}, s), nil
}

func (f *fakeDB) Begin(ctx context.Context) (domain.Tx, error) {
	if f.beginErr != nil {
		return nil, f.beginErr
	}
	s, _ := ctx.Value(txKey{}).(domain.Session)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.begins++
	f.roles = append(f.roles, s.Role)
	return &fakeTx{f: f, session: s}, nil
}

func (f *fakeDB) ran(sql string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, s := range f.stmts {
		if s == sql {
			n++
		}
	}
	return n
}

type fakeTx struct {
	f       *fakeDB
	session domain.Session
}

func (t *fakeTx) run(sql string, args []any) ([]map[string]any, error) {
	t.f.mu.Lock()
	t.f.stmts = append(t.f.stmts, sql)
	if !registeredSQL[sql] {
		t.f.unknownSQL = append(t.f.unknownSQL, sql)
	}
	t.f.mu.Unlock()
	if t.f.handler == nil {
		return nil, nil
	}
	return t.f.handler(sql, args)
}

func (t *fakeTx) Query(_ context.Context, sql string, args ...any) ([]map[string]any, error) {
	return t.run(sql, args)
}

func (t *fakeTx) QueryRow(_ context.Context, sql string, args ...any) (map[string]any, error) {
	rows, err := t.run(sql, args)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

func (t *fakeTx) Exec(_ context.Context, sql string, args ...any) (int64, error) {
	_, err := t.run(sql, args)
	if n, ok := t.f.execRows[sql]; ok {
		return n, err
	}
	return 1, err
}

func (t *fakeTx) Commit(context.Context) error {
	t.f.mu.Lock()
	t.f.commits++
	t.f.mu.Unlock()
	return nil
}

func (t *fakeTx) Rollback(context.Context) error {
	t.f.mu.Lock()
	t.f.rollbacks++
	t.f.mu.Unlock()
	return nil
}

type fakeSender struct {
	mu      sync.Mutex
	batches map[string][]realtime.Batch
	err     error
	unknown []string
	active  int
	maxSeen int
	hold    time.Duration
	onSend  func()
	left    []time.Duration
}

func (s *fakeSender) Send(ctx context.Context, url string, b realtime.Batch) (realtime.SendResp, error) {
	s.mu.Lock()
	if d, ok := ctx.Deadline(); ok {
		s.left = append(s.left, time.Until(d))
	}
	s.active++
	s.maxSeen = max(s.maxSeen, s.active)
	s.mu.Unlock()
	time.Sleep(s.hold)
	if s.onSend != nil {
		s.onSend()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active--
	if s.batches == nil {
		s.batches = map[string][]realtime.Batch{}
	}
	s.batches[url] = append(s.batches[url], b)
	return realtime.SendResp{V: 1, Unknown: s.unknown}, s.err
}

type fix struct {
	t      testing.TB
	e      *Engine
	db     *fakeDB
	sender *fakeSender
	cfg    *domain.Config

	others     int
	gwRows     [][]map[string]any
	gwCalls    int
	authRead   []any
	authWrite  []any
	sub        map[string]any
	deleted    []map[string]any
	connTopics []map[string]any
	failExec   map[string]error
	joins      []joinArgs
	joinOld    map[string]any
	joinState  []map[string]any
}

func newFix(t testing.TB) *fix {
	t.Helper()
	t.Setenv("INSTANCEZ_PUBLISHABLE_KEY", testPK)
	t.Setenv("INSTANCEZ_SECRET_KEY", testSK)
	km, err := app.NewInMemoryJWTKeyManager("k1", testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	f := &fix{t: t, db: &fakeDB{}, sender: &fakeSender{}, cfg: &domain.Config{Version: 1}, failExec: map[string]error{}}
	f.db.handler = f.handle
	f.e = New(Deps{
		DB: domain.RequestDB{Database: f.db}, Keys: km, Config: func() *domain.Config { return f.cfg },
		Local: realtime.GatewayRef{ID: "gw1"}, LocalSender: f.sender, Remote: f.sender,
	})
	f.e.s.sw.lastSweep = time.Now()
	f.e.s.sw.boots["gw1"] = "b1"
	t.Cleanup(func() {
		f.db.mu.Lock()
		defer f.db.mu.Unlock()
		if len(f.db.unknownSQL) > 0 {
			t.Errorf("unregistered SQL: %q", f.db.unknownSQL)
		}
	})
	return f
}

func (f *fix) handle(sql string, args []any) ([]map[string]any, error) {
	if err := f.failExec[sql]; err != nil {
		return nil, err
	}
	switch sql {
	case sqlJoin:
		return f.fakeJoin(args[0].(string))
	case sqlLiveGateways:
		if len(f.gwRows) == 0 {
			return nil, nil
		}
		rows := f.gwRows[min(f.gwCalls, len(f.gwRows)-1)]
		f.gwCalls++
		return rows, nil
	case sqlAuthorize:
		r, w := f.authRead, f.authWrite
		if r == nil {
			r = allTrue(len(args[1].([]string)))
		}
		if w == nil {
			w = allTrue(len(args[2].([]string)))
		}
		return []map[string]any{{"read_ok": r, "write_ok": w}}, nil
	case sqlGetSub:
		if f.sub == nil {
			return nil, nil
		}
		return []map[string]any{f.sub}, nil
	case sqlDeleteSubs:
		return f.deleted, nil
	case sqlConnTopics, sqlConnsTopics:
		return f.connTopics, nil
	}
	return nil, nil
}

// fakeJoin answers realtime._join: prev and cur come from gwRows, the cap from others.
func (f *fix) fakeJoin(arg string) ([]map[string]any, error) {
	var a joinArgs
	if err := json.Unmarshal([]byte(arg), &a); err != nil {
		return nil, err
	}
	f.db.mu.Lock()
	defer f.db.mu.Unlock()
	res := map[string]any{"prev": []any{}, "cur": []any{}}
	if a.MaxChannels > 0 && f.others >= a.MaxChannels {
		res = map[string]any{"limit": true}
	} else {
		f.joins = append(f.joins, a)
		if n := len(f.gwRows); n > 0 {
			res["prev"], res["cur"] = f.gwRows[0], f.gwRows[min(1, n-1)]
		}
		res["old"] = f.joinOld
		if a.WantState {
			res["state"] = append([]map[string]any{}, f.joinState...)
		}
	}
	b, err := json.Marshal(res)
	return []map[string]any{{"r": string(b)}}, err
}

func allTrue(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = true
	}
	return out
}

func gwRow(topic string, private bool, id string) map[string]any {
	return map[string]any{"topic": topic, "private": private, "gateway_id": id, "url": "http://" + id}
}

func subRowFor(topic, joinRef, role, userID string, private bool, claims map[string]any) map[string]any {
	return map[string]any{
		"conn_id": "c1", "topic": topic, "private": private, "join_ref": joinRef, "gateway_id": "gw1", "boot": "b1",
		"vsn": "2.0.0", "role": role, "user_id": userID, "email": "", "claims": claimsJSON(claims),
		"token_exp": int64(0), "self": false, "ack": false, "presence_enabled": false,
	}
}

func (f *fix) token(claims jwt.MapClaims) string {
	f.t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = "k1"
	s, err := tok.SignedString(testKey(f.t))
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *fix) userToken(sub string, ttl time.Duration) string {
	return f.token(jwt.MapClaims{"sub": sub, "role": "authenticated", "exp": time.Now().Add(ttl).Unix()})
}

func frameEv(kind, apikey, event, topic, joinRef, ref string, payload any) realtime.Event {
	b, _ := json.Marshal(payload)
	if payload == nil {
		b = nil
	}
	return realtime.Event{
		V: 1, Gateway: realtime.GatewayRef{ID: "gw1", Boot: "b1", URL: "http://gw1"}, Host: "h.example.com",
		Conn: "c1", APIKey: apikey, Vsn: "2.0.0", Kind: kind,
		Frame: &realtime.Frame{JoinRef: &joinRef, Ref: &ref, Topic: topic, Event: event, Payload: b},
	}
}

func joinEv(apikey, topic string, payload any) realtime.Event {
	return frameEv("frame", apikey, "phx_join", topic, "1", "2", payload)
}

func (f *fix) event(ev realtime.Event) realtime.Result {
	f.t.Helper()
	res, err := f.e.Event(context.Background(), ev)
	if err != nil {
		f.t.Fatalf("event: %v", err)
	}
	return res
}

func events(res realtime.Result) []string {
	var out []string
	for _, m := range res.Messages {
		out = append(out, m.Event)
	}
	return out
}

func data(t testing.TB, m realtime.Outbound) map[string]any {
	t.Helper()
	var d map[string]any
	if err := json.Unmarshal(m.Data, &d); err != nil {
		t.Fatalf("decode %s: %v", m.Data, err)
	}
	return d
}

func replyOf(t testing.TB, res realtime.Result) (status string, response map[string]any) {
	t.Helper()
	for _, m := range res.Messages {
		if m.Event == "phx_reply" {
			d := data(t, m)
			resp, _ := d["response"].(map[string]any)
			return d["status"].(string), resp
		}
	}
	t.Fatalf("no phx_reply in %v", events(res))
	return "", nil
}

func opsOf(res realtime.Result, op string) []realtime.ChannelOp {
	var out []realtime.ChannelOp
	for _, c := range res.Channels {
		if c.Op == op {
			out = append(out, c)
		}
	}
	return out
}

func TestConnect(t *testing.T) {
	f := newFix(t)
	zero := 0
	f.cfg.Realtime = &domain.Realtime{Limits: domain.RealtimeLimits{MaxConnections: &zero}}
	cases := []struct {
		name, key string
		status    int
		msg       string
	}{
		{"missing", "", 401, "API key is missing"},
		{"unknown", "nope", 401, "Invalid API key"},
		{"publishable", testPK, 0, ""},
		{"secret", testSK, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := f.event(realtime.Event{V: 1, Kind: "connect", APIKey: tc.key, Host: "h.example.com"})
			if tc.status == 0 {
				if res.Reject != nil || res.Limits == nil || res.Limits.MaxConnections != 200 {
					t.Fatalf("want accept with default limits, got %+v limits=%+v", res.Reject, res.Limits)
				}
				return
			}
			if res.Reject == nil || res.Reject.Status != tc.status || res.Reject.Error != tc.msg {
				t.Fatalf("reject = %+v", res.Reject)
			}
		})
	}
	if f.db.begins != 0 {
		t.Fatalf("connect must not touch the database")
	}
}

func TestConnectCapsClamp(t *testing.T) {
	f := newFix(t)
	f.e.s.d.Caps = realtime.Caps{MaxConnections: 5}
	res := f.event(realtime.Event{V: 1, Kind: "connect", APIKey: testPK})
	if res.Limits.MaxConnections != 5 {
		t.Fatalf("cap not applied: %+v", res.Limits)
	}
}

func TestConnectCapAboveDefaultApplies(t *testing.T) {
	f := newFix(t)
	f.e.s.d.Caps = realtime.Caps{MaxConnections: 1000, MessagesPerSecond: 500}
	res := f.event(realtime.Event{V: 1, Kind: "connect", APIKey: testPK})
	if res.Limits.MaxConnections != 1000 || res.Limits.MessagesPerSecond != 500 {
		t.Fatalf("unset YAML limits must take the cap: %+v", res.Limits)
	}
}

func TestEventRejectsBadInput(t *testing.T) {
	f := newFix(t)
	for name, ev := range map[string]realtime.Event{
		"version":    {V: 2, Kind: "connect"},
		"kind":       {V: 1, Kind: "bogus"},
		"nil frame":  {V: 1, Kind: "frame"},
		"zero value": {},
	} {
		if _, err := f.e.Event(context.Background(), ev); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestJoinTopicValidation(t *testing.T) {
	cases := []struct {
		name, topic string
		ok          bool
	}{
		{"empty", "", false},
		{"prefix only", "realtime:", false},
		{"no prefix", "room", false},
		{"256 bytes", "realtime:" + strings.Repeat("a", 247), false},
		{"255 bytes", "realtime:" + strings.Repeat("a", 246), true},
		{"nul", "realtime:ro\x00om", false},
		{"invalid utf8", "realtime:ro\xffom", false},
		{"emoji", "realtime:room-\U0001F680", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFix(t)
			res := f.event(joinEv(testPK, tc.topic, map[string]any{}))
			status, resp := replyOf(t, res)
			if tc.ok {
				if status != "ok" || len(opsOf(res, "set")) != 1 {
					t.Fatalf("want ok join, got %s %v", status, resp)
				}
				return
			}
			if status != "error" || !strings.HasPrefix(resp["reason"].(string), "InvalidTopic") {
				t.Fatalf("got %s %v", status, resp)
			}
			if got := events(res); len(got) != 2 || got[1] != "phx_close" {
				t.Fatalf("permanent failure must close: %v", got)
			}
			if f.db.begins != 0 {
				t.Fatalf("invalid topic reached the database")
			}
		})
	}
}

func TestJoinMalformedPayload(t *testing.T) {
	f := newFix(t)
	for _, payload := range []string{`{"config":`, `{"config":{"private":"yes"}}`, `[]`} {
		ev := joinEv(testPK, "realtime:r", nil)
		ev.Frame.Payload = json.RawMessage(payload)
		res := f.event(ev)
		if status, resp := replyOf(t, res); status != "error" || !strings.HasPrefix(resp["reason"].(string), "InvalidJoinPayload") {
			t.Errorf("%s: got %s %v", payload, status, resp)
		}
	}
	for _, payload := range []string{``, `null`, `{}`} {
		ev := joinEv(testPK, "realtime:r", nil)
		ev.Frame.Payload = json.RawMessage(payload)
		if status, _ := replyOf(t, f.event(ev)); status != "ok" {
			t.Errorf("%q should join with defaults", payload)
		}
	}
}

func TestJoinPrivateOnly(t *testing.T) {
	f := newFix(t)
	no := false
	f.cfg.Realtime = &domain.Realtime{PublicChannels: &no}
	res := f.event(joinEv(testPK, "realtime:r", map[string]any{"config": map[string]any{"private": false}}))
	status, resp := replyOf(t, res)
	if status != "error" || resp["reason"] != "PrivateOnly: This project only allows private channels" {
		t.Fatalf("got %s %v", status, resp)
	}
	if got := events(res); got[len(got)-1] != "phx_close" {
		t.Fatalf("must be permanent: %v", got)
	}
	res = f.event(joinEv(testPK, "realtime:r", map[string]any{"config": map[string]any{"private": true}}))
	if status, _ := replyOf(t, res); status != "ok" {
		t.Fatalf("private join must pass")
	}
}

func TestJoinChannelLimit(t *testing.T) {
	for _, tc := range []struct {
		others int
		ok     bool
	}{{0, true}, {99, true}, {100, false}, {5000, false}} {
		f := newFix(t)
		f.others = tc.others
		res := f.event(joinEv(testPK, "realtime:r", map[string]any{}))
		status, resp := replyOf(t, res)
		if tc.ok != (status == "ok") {
			t.Fatalf("others=%d: got %s %v", tc.others, status, resp)
		}
		if !tc.ok {
			if resp["reason"] != "ChannelRateLimitReached: Too many channels" || len(res.Messages) != 1 {
				t.Fatalf("limit must be a retryable error without phx_close: %v %v", resp, events(res))
			}
			if len(f.joins) != 0 || f.db.rollbacks != 1 || f.db.commits != 0 {
				t.Fatalf("limit hit must write nothing: joins=%d rollbacks=%d commits=%d", len(f.joins), f.db.rollbacks, f.db.commits)
			}
		}
	}
}

func TestJoinChannelLimitHonoursConfig(t *testing.T) {
	f := newFix(t)
	two := 2
	f.cfg.Realtime = &domain.Realtime{Limits: domain.RealtimeLimits{ChannelsPerConnection: &two}}
	f.others = 2
	if status, _ := replyOf(t, f.event(joinEv(testPK, "realtime:r", map[string]any{}))); status != "error" {
		t.Fatal("configured limit ignored")
	}
}

func TestJoinPublicHasPublicGrant(t *testing.T) {
	f := newFix(t)
	res := f.event(joinEv(testPK, "realtime:r", map[string]any{"config": map[string]any{
		"broadcast": map[string]any{"self": true, "ack": true},
	}}))
	g := opsOf(res, "set")[0].Grant
	if !g.Read || !g.Write || g.Private || !g.Self || !g.Ack || g.Exp != 0 || g.Fanout != "local" || g.Vsn != "2.0.0" {
		t.Fatalf("grant = %+v", g)
	}
	if f.db.ran(sqlAuthorize) != 0 {
		t.Fatal("public channel must not authorize")
	}
}

func TestAccessTokenTable(t *testing.T) {
	type tc struct {
		name       string
		token      func(*fix) string
		wantReply  bool
		wantClose  bool
		wantRole   string
		wantUpdate bool
	}
	authed := map[string]any{"sub": testUA, "role": "authenticated"}
	cases := []tc{
		{name: "empty", token: func(*fix) string { return "" }, wantReply: true},
		{name: "publishable switches to anon", token: func(*fix) string { return testPK }, wantReply: true, wantRole: "anon", wantUpdate: true},
		{name: "secret switches to service", token: func(*fix) string { return testSK }, wantReply: true, wantRole: "service_role", wantUpdate: true},
		{name: "expired", token: func(f *fix) string { return f.userToken(testUA, -time.Hour) }, wantClose: true},
		{name: "malformed", token: func(*fix) string { return "garbage" }, wantClose: true},
		{name: "service_role jwt rejected", token: func(f *fix) string {
			return f.token(jwt.MapClaims{"sub": testUA, "role": "service_role", "exp": time.Now().Add(time.Hour).Unix()})
		}, wantClose: true},
		{name: "new user updates claims", token: func(f *fix) string { return f.userToken(testUB, time.Hour) }, wantReply: true, wantRole: "authenticated", wantUpdate: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFix(t)
			f.sub = subRowFor("realtime:r", "1", "authenticated", testUA, true, authed)
			f.sub["presence_enabled"] = false
			payload := map[string]any{"access_token": c.token(f)}
			res := f.event(frameEv("frame", testPK, "access_token", "realtime:r", "1", "9", payload))
			if c.wantClose {
				got := events(res)
				if len(got) < 2 || got[0] != "system" || got[1] != "phx_close" {
					t.Fatalf("want system then phx_close, got %v", got)
				}
				if d := data(t, res.Messages[0]); d["status"] != "error" || d["channel"] != "r" || d["extension"] != "system" {
					t.Fatalf("system payload %v", d)
				}
				if f.db.ran(sqlUpdateIdentity) != 0 || f.db.ran(sqlDeleteSubs) != 1 {
					t.Fatalf("closed channel must be deleted and never updated")
				}
				return
			}
			if status, _ := replyOf(t, res); status != "ok" {
				t.Fatalf("want ok reply")
			}
			if got := f.db.ran(sqlUpdateIdentity) == 1; got != c.wantUpdate {
				t.Fatalf("update = %v, want %v", got, c.wantUpdate)
			}
			if c.wantUpdate {
				if f.db.roles[len(f.db.roles)-2] != c.wantRole {
					t.Fatalf("authorize ran as %v, want %s", f.db.roles, c.wantRole)
				}
				if set := opsOf(res, "set"); len(set) != 1 || set[0].JoinRef != "1" {
					t.Fatalf("want updated grant, got %+v", res.Channels)
				}
			}
		})
	}
}

func TestAccessTokenSameTokenIgnored(t *testing.T) {
	f := newFix(t)
	tok := f.userToken(testUA, time.Hour)
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(tok, claims); err != nil {
		t.Fatal(err)
	}
	f.sub = subRowFor("realtime:r", "1", "authenticated", testUA, true, claims)
	res := f.event(frameEv("frame", testPK, "access_token", "realtime:r", "1", "9", map[string]any{"access_token": tok}))
	if status, _ := replyOf(t, res); status != "ok" || f.db.ran(sqlUpdateIdentity) != 0 || f.db.ran(sqlAuthorize) != 0 {
		t.Fatalf("identical token must be a no-op")
	}
}

func TestAccessTokenLostReadCloses(t *testing.T) {
	f := newFix(t)
	f.sub = subRowFor("realtime:r", "1", "authenticated", testUA, true, map[string]any{"sub": testUA})
	f.authRead = []any{false}
	f.authWrite = []any{false, false, false}
	res := f.event(frameEv("frame", testPK, "access_token", "realtime:r", "1", "9", map[string]any{"access_token": f.userToken(testUB, time.Hour)}))
	if got := events(res); len(got) < 2 || got[0] != "system" || got[1] != "phx_close" {
		t.Fatalf("got %v", got)
	}
	if msg := data(t, res.Messages[0])["message"]; msg != "You no longer have permission to read from this Channel topic: r" {
		t.Fatalf("message %v", msg)
	}
	if f.db.ran(sqlUpdateIdentity) != 0 {
		t.Fatal("denied refresh must not update the row")
	}
}

func TestAccessTokenExpiredMessage(t *testing.T) {
	f := newFix(t)
	f.sub = subRowFor("realtime:r", "1", "authenticated", testUA, false, map[string]any{"sub": testUA})
	res := f.event(frameEv("frame", testPK, "access_token", "realtime:r", "1", "9", map[string]any{"access_token": f.userToken(testUA, -time.Hour)}))
	msg, _ := data(t, res.Messages[0])["message"].(string)
	if !strings.HasPrefix(msg, "Token has expired ") || !strings.HasSuffix(msg, " seconds ago") {
		t.Fatalf("message %q", msg)
	}
}

func TestClaimsRebuildForAuthJWT(t *testing.T) {
	claims := map[string]any{"sub": testUA, "role": "authenticated", "app_metadata": map[string]any{"tier": "pro"}}
	s := sessionFor("authenticated", testUA, "a@b.c", claims)
	parts := strings.Split(s.JWT, ".")
	if len(parts) != 3 || parts[0] != "x" || parts[2] != "x" {
		t.Fatalf("jwt = %q", s.JWT)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	if err := json.Unmarshal(raw, &back); err != nil || back["sub"] != testUA || back["app_metadata"].(map[string]any)["tier"] != "pro" {
		t.Fatalf("claims %s err %v", raw, err)
	}
	if !s.IsAuthenticated || s.UserID != testUA || s.Email != "a@b.c" {
		t.Fatalf("session = %+v", s)
	}
	for _, empty := range []map[string]any{nil, {}} {
		if got := sessionFor("anon", "", "", empty); got.JWT != "" || got.IsAuthenticated {
			t.Fatalf("empty claims must give no jwt: %+v", got)
		}
	}
}

func TestLoadSubRebuildsSession(t *testing.T) {
	f := newFix(t)
	f.sub = subRowFor("realtime:r", "7", "authenticated", testUA, true, map[string]any{"sub": testUA})
	f.sub["token_exp"] = int64(1900000000)
	f.sub["email"] = "u@x.io"
	row, err := f.e.s.loadSub(context.Background(), "c1", "realtime:r")
	if err != nil || row == nil {
		t.Fatalf("loadSub: %v %v", row, err)
	}
	s := row.Sub
	if s.SubTopic != "r" || s.JoinRef != "7" || !s.Private || s.Session.UserID != testUA || s.Session.Email != "u@x.io" ||
		!strings.HasPrefix(s.Session.JWT, "x.") || s.TokenExp == nil || s.TokenExp.Unix() != 1900000000 {
		t.Fatalf("sub = %+v", s)
	}
	f.sub = nil
	if row, err := f.e.s.loadSub(context.Background(), "c1", "realtime:r"); row != nil || err != nil {
		t.Fatalf("missing sub = %v %v", row, err)
	}
}

func TestRegressionJoinReplyOmitsPostgresChangesWhenNone(t *testing.T) {
	f := newFix(t)
	res := f.event(joinEv(testPK, "realtime:r", map[string]any{"config": map[string]any{"postgres_changes": []any{}}}))
	if string(res.Messages[0].Data) != `{"response":{},"status":"ok"}` {
		t.Fatalf("reply = %s", res.Messages[0].Data)
	}
}

func TestRegressionPushCarriesJoinRef(t *testing.T) {
	f := newFix(t)
	res := f.event(joinEv(testPK, "realtime:r", map[string]any{"config": map[string]any{"broadcast": map[string]any{"replication_ready": true}}}))
	if len(res.Messages) < 2 {
		t.Fatalf("want reply and push, got %v", events(res))
	}
	for _, m := range res.Messages {
		for _, to := range m.To {
			if to.JoinRef != "1" || to.Conn != "c1" || to.Topic != "realtime:r" {
				t.Fatalf("%s recipient %+v lacks join_ref", m.Event, to)
			}
			if m.Event != "phx_reply" && to.Ref != "" {
				t.Fatalf("%s push must not carry a ref", m.Event)
			}
		}
	}
}

func TestReplicationReadySystemOk(t *testing.T) {
	f := newFix(t)
	res := f.event(joinEv(testPK, "realtime:room", map[string]any{"config": map[string]any{"broadcast": map[string]any{"replication_ready": true}}}))
	want := map[string]any{"extension": "system", "status": "ok", "message": "Replication connection established", "channel": "room"}
	got := data(t, res.Messages[1])
	if res.Messages[1].Event != "system" || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v", got)
	}
	res = f.event(joinEv(testPK, "realtime:room", map[string]any{}))
	if len(res.Messages) != 1 {
		t.Fatalf("no replication_ready push expected: %v", events(res))
	}
}

func TestRegressionJoinExpiredJWTRetryable(t *testing.T) {
	f := newFix(t)
	res := f.event(joinEv(testPK, "realtime:r", map[string]any{"access_token": f.userToken(testUA, -time.Hour)}))
	status, resp := replyOf(t, res)
	if status != "error" || !strings.HasPrefix(resp["reason"].(string), "InvalidJWTToken: Token has expired ") {
		t.Fatalf("got %s %v", status, resp)
	}
	if got := events(res); len(got) != 1 {
		t.Fatalf("expired join must not phx_close: %v", got)
	}
	if f.db.begins != 0 || len(res.Channels) != 0 {
		t.Fatal("expired join must not touch state")
	}
}

func TestJoinCredentialErrors(t *testing.T) {
	f := newFix(t)
	noExp := f.token(jwt.MapClaims{"sub": testUA, "role": "authenticated"})
	for name, tc := range map[string]struct{ apikey, token, reason string }{
		"missing exp": {testPK, noExp, "InvalidJWTToken: Fields `role` and `exp` are required in JWT"},
		"malformed":   {testPK, "a.b.c", "MalformedJWT: The token provided is not a valid JWT"},
		"bad sig":     {testPK, tamper(f.userToken(testUA, time.Hour)), "JwtSignatureError: Failed to validate JWT signature"},
		"bad apikey":  {"nope", "", "Invalid API key"},
		"no sub": {testPK, f.token(jwt.MapClaims{"role": "authenticated", "exp": time.Now().Add(time.Hour).Unix()}),
			"InvalidJWTToken: missing sub claim"},
	} {
		res := f.event(joinEv(tc.apikey, "realtime:r", map[string]any{"access_token": tc.token}))
		status, resp := replyOf(t, res)
		if status != "error" || resp["reason"] != tc.reason || len(res.Messages) != 1 {
			t.Errorf("%s: got %s %v (%v)", name, status, resp, events(res))
		}
	}
	if f.db.begins != 0 {
		t.Fatal("credential failures must not open a transaction")
	}
}

func tamper(tok string) string {
	parts := strings.Split(tok, ".")
	parts[2] = strings.Repeat("A", len(parts[2]))
	return strings.Join(parts, ".")
}

func TestRegressionSecretKeyNotService_roleViaJWT(t *testing.T) {
	f := newFix(t)
	svcJWT := f.token(jwt.MapClaims{"sub": testUA, "role": "service_role", "exp": time.Now().Add(time.Hour).Unix()})
	res := f.event(joinEv(testPK, "realtime:r", map[string]any{"access_token": svcJWT}))
	if status, resp := replyOf(t, res); status != "error" || resp["reason"] != "InvalidJWTToken: unsupported role" {
		t.Fatalf("service_role JWT accepted: %s %v", status, resp)
	}
	if len(f.joins) != 0 {
		t.Fatal("rejected token inserted a row")
	}
	// Only the opaque secret key yields service_role.
	res = f.event(joinEv(testSK, "realtime:r", map[string]any{}))
	if status, _ := replyOf(t, res); status != "ok" {
		t.Fatal("secret key join failed")
	}
	// A user JWT on a secret-key socket is that user, never service_role.
	f.event(joinEv(testSK, "realtime:r", map[string]any{"access_token": f.userToken(testUA, time.Hour)}))
	if len(f.joins) != 2 || f.joins[1].Role != "authenticated" {
		t.Fatalf("joins = %+v", f.joins)
	}
}

func TestRegressionBadRefreshNeverDowngrades(t *testing.T) {
	f := newFix(t)
	f.sub = subRowFor("realtime:r", "1", "authenticated", testUA, true, map[string]any{"sub": testUA})
	res := f.event(frameEv("frame", testPK, "access_token", "realtime:r", "1", "9", map[string]any{"access_token": tamper(f.userToken(testUA, time.Hour))}))
	if got := events(res); got[0] != "system" || got[1] != "phx_close" {
		t.Fatalf("got %v", got)
	}
	for _, r := range f.db.roles {
		if r == "anon" {
			t.Fatalf("a bad refresh authorized as anon: %v", f.db.roles)
		}
	}
	if f.db.ran(sqlUpdateIdentity) != 0 || len(opsOf(res, "del")) != 1 {
		t.Fatal("bad refresh must delete the channel, not rewrite identity")
	}
}

func TestUnmatchedTopicReply(t *testing.T) {
	f := newFix(t)
	for _, event := range []string{"broadcast", "presence", "phx_leave", "access_token"} {
		res := f.event(frameEv("frame", testPK, event, "realtime:nope", "1", "5", map[string]any{}))
		status, resp := replyOf(t, res)
		if status != "error" || resp["reason"] != "unmatched topic" || res.Messages[0].To[0].Ref != "5" {
			t.Errorf("%s: %s %v", event, status, resp)
		}
	}
	ev := frameEv("frame", testPK, "broadcast", "realtime:nope", "1", "5", map[string]any{})
	ev.Frame.Ref = nil
	if res := f.event(ev); len(res.Messages) != 0 {
		t.Fatalf("no ref, no reply: %v", events(res))
	}
	f.sub = subRowFor("realtime:r", "OLD", "anon", "", false, nil)
	res := f.event(frameEv("frame", testPK, "phx_leave", "realtime:r", "NEW", "5", map[string]any{}))
	if status, _ := replyOf(t, res); status != "error" || f.db.ran(sqlDeleteSubs) != 0 {
		t.Fatal("stale join_ref must not leave the current channel")
	}
}

func TestLeaveSendsClose(t *testing.T) {
	f := newFix(t)
	f.sub = subRowFor("realtime:r", "1", "anon", "", false, nil)
	f.gwRows = [][]map[string]any{{gwRow("realtime:r", false, "gw1")}, {}}
	res := f.event(frameEv("frame", testPK, "phx_leave", "realtime:r", "1", "8", map[string]any{}))
	if got := events(res); len(got) != 2 || got[0] != "phx_reply" || got[1] != "phx_close" {
		t.Fatalf("got %v", got)
	}
	if res.Messages[0].To[0].Ref != "8" || res.Messages[1].To[0].Ref != "" || res.Messages[1].To[0].JoinRef != "1" {
		t.Fatalf("refs wrong: %+v", res.Messages)
	}
	if del := opsOf(res, "del"); len(del) != 1 || del[0].Conn != "c1" || del[0].JoinRef != "1" {
		t.Fatalf("channels %+v", res.Channels)
	}
	if f.db.commits < 2 || f.db.ran(sqlDeleteSubs) != 1 {
		t.Fatal("leave must delete in a committed tx")
	}
}

func TestJoinAfterOrder(t *testing.T) {
	f := newFix(t)
	f.cfg = bindingsCfg()
	f.authRead = []any{true, true}
	f.joinState = []map[string]any{{"key": "ada", "phx_ref": "r1", "meta": json.RawMessage(`{}`)}}
	replayRowsFix(f, []map[string]any{{"id": "id-1", "event": "a", "payload": `{"n":1}`}}, nil)
	cfg := map[string]any{
		"private":          true,
		"presence":         map[string]any{"enabled": true},
		"broadcast":        map[string]any{"replication_ready": true, "replay": map[string]any{}},
		"postgres_changes": []bnd{ins("*", "public", "todos")},
	}
	res := f.event(joinEv(testPK, "realtime:r", map[string]any{"config": cfg, "access_token": f.userToken(testUA, time.Hour)}))
	want := []string{"phx_reply", "presence_state", "system", "system", "broadcast"}
	if got := events(res); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("order %v, want %v", got, want)
	}
	if data(t, res.Messages[2])["extension"] != "postgres_changes" || data(t, res.Messages[3])["extension"] != "system" {
		t.Fatalf("system order wrong")
	}
}

func TestJoinStatementFailureRollsBack(t *testing.T) {
	f := newFix(t)
	boom := errors.New("boom")
	f.failExec[sqlJoin] = boom
	_, err := f.e.Event(context.Background(), joinEv(testPK, "realtime:r", map[string]any{}))
	if !errors.Is(err, boom) || f.db.commits != 0 || f.db.rollbacks != 1 {
		t.Fatalf("err=%v commits=%d rollbacks=%d", err, f.db.commits, f.db.rollbacks)
	}
}

func TestJoinReplayFailRollsBack(t *testing.T) {
	f := newFix(t)
	f.authRead = []any{true}
	res := f.event(joinEv(testPK, "realtime:r", replayJoin(f, map[string]any{"limit": "x"}, true)))
	status, resp := replyOf(t, res)
	if status != "error" || resp["reason"] != "UnableToReplayMessages: Replay params are not valid" || events(res)[1] != "phx_close" || len(res.Channels) != 0 {
		t.Fatalf("got %s %v %v", status, resp, events(res))
	}
	if f.db.rollbacks != 2 {
		t.Fatalf("join tx and probe tx must both roll back: %d", f.db.rollbacks)
	}
}

func TestJoinReplayQueryFailureIsRetryable(t *testing.T) {
	f := newFix(t)
	f.authRead = []any{true}
	replayRowsFix(f, nil, errors.New("slow"))
	res := f.event(joinEv(testPK, "realtime:r", replayJoin(f, map[string]any{}, true)))
	if status, _ := replyOf(t, res); status != "error" || slices.Contains(events(res), "phx_close") {
		t.Fatalf("retryable replay failure must not close: %v", events(res))
	}
}

func TestJoinPrivateAuthorization(t *testing.T) {
	priv := map[string]any{"config": map[string]any{"private": true, "presence": map[string]any{"enabled": true}}}
	t.Run("denied", func(t *testing.T) {
		f := newFix(t)
		f.authRead, f.authWrite = []any{false, false}, []any{false, false, false}
		res := f.event(joinEv(testPK, "realtime:r", priv))
		status, resp := replyOf(t, res)
		if status != "error" || resp["reason"] != "Unauthorized: You do not have permissions to read from this Channel topic: r" || events(res)[1] != "phx_close" {
			t.Fatalf("got %s %v %v", status, resp, events(res))
		}
		if len(f.joins) != 0 {
			t.Fatal("denied join must not persist or lock")
		}
	})
	t.Run("presence read only is enough", func(t *testing.T) {
		f := newFix(t)
		f.authRead, f.authWrite = []any{false, true}, []any{false, true, false}
		res := f.event(joinEv(testPK, "realtime:r", priv))
		if status, _ := replyOf(t, res); status != "ok" {
			t.Fatal("presence read must allow the join")
		}
		if g := opsOf(res, "set")[0].Grant; g.Read || g.Write || !g.Presence || !g.Private {
			t.Fatalf("grant %+v", g)
		}
	})
	t.Run("runs as the user", func(t *testing.T) {
		f := newFix(t)
		f.event(joinEv(testPK, "realtime:r", map[string]any{"access_token": f.userToken(testUA, time.Hour), "config": map[string]any{"private": true}}))
		if !slices.Contains(f.db.roles, "authenticated") {
			t.Fatalf("authorize must run as the user: %v", f.db.roles)
		}
		if f.db.rollbacks == 0 {
			t.Fatal("probe tx must roll back")
		}
	})
	t.Run("broadcast only when presence disabled", func(t *testing.T) {
		f := newFix(t)
		var seen []any
		prev := f.db.handler
		f.db.handler = func(sql string, args []any) ([]map[string]any, error) {
			if sql == sqlAuthorize {
				seen = args
			}
			return prev(sql, args)
		}
		f.authRead = []any{true}
		f.event(joinEv(testPK, "realtime:r", map[string]any{"config": map[string]any{"private": true}}))
		if fmt.Sprint(seen[1]) != "[broadcast]" || fmt.Sprint(seen[2]) != "[broadcast presence persistence]" || seen[0] != "r" {
			t.Fatalf("authorize args %v", seen)
		}
	})
}

func TestJoinStoresExpAndGrantExp(t *testing.T) {
	f := newFix(t)
	res := f.event(joinEv(testPK, "realtime:r", map[string]any{"access_token": f.userToken(testUA, time.Hour)}))
	if g := opsOf(res, "set")[0].Grant; g.Exp < time.Now().Unix() || g.Exp > time.Now().Add(2*time.Hour).Unix() {
		t.Fatalf("exp %d", g.Exp)
	}
}

func TestJoinFanoutCrossing(t *testing.T) {
	two := []map[string]any{gwRow("realtime:r", false, "gw1"), gwRow("realtime:r", false, "gw2")}
	one := []map[string]any{gwRow("realtime:r", false, "gw1")}
	t.Run("one to two", func(t *testing.T) {
		f := newFix(t)
		f.gwRows = [][]map[string]any{one, two}
		res := f.event(joinEv(testPK, "realtime:r", map[string]any{}))
		if g := opsOf(res, "set")[0].Grant; g.Fanout != "serve" {
			t.Fatalf("grant fanout %s", g.Fanout)
		}
		if ops := opsOf(res, "fanout"); len(ops) != 1 || ops[0].Fanout != "serve" || ops[0].Topic != "realtime:r" {
			t.Fatalf("caller ops %+v", res.Channels)
		}
		b := f.sender.batches["http://gw2"]
		if len(b) != 1 || b[0].Host != "h.example.com" || b[0].V != 1 || len(b[0].Channels) != 1 || b[0].Channels[0].Fanout != "serve" {
			t.Fatalf("sent %+v", f.sender.batches)
		}
		if _, ok := f.sender.batches["http://gw1"]; ok {
			t.Fatal("caller gateway must be answered in the response, not via send")
		}
	})
	t.Run("already two, no flip", func(t *testing.T) {
		f := newFix(t)
		f.gwRows = [][]map[string]any{two, two}
		res := f.event(joinEv(testPK, "realtime:r", map[string]any{}))
		if len(opsOf(res, "fanout")) != 0 || len(f.sender.batches) != 0 {
			t.Fatal("no crossing, no ops")
		}
		if g := opsOf(res, "set")[0].Grant; g.Fanout != "serve" {
			t.Fatalf("grant fanout %s", g.Fanout)
		}
	})
	t.Run("two to one on leave", func(t *testing.T) {
		f := newFix(t)
		f.sub = subRowFor("realtime:r", "1", "anon", "", false, nil)
		f.gwRows = [][]map[string]any{two, {gwRow("realtime:r", false, "gw2")}}
		res := f.event(frameEv("frame", testPK, "phx_leave", "realtime:r", "1", "3", map[string]any{}))
		if len(opsOf(res, "fanout")) != 0 {
			t.Fatalf("caller gw left the topic, nothing to tell it: %+v", res.Channels)
		}
		b := f.sender.batches["http://gw2"]
		if len(b) != 1 || b[0].Channels[0].Fanout != "local" {
			t.Fatalf("sent %+v", f.sender.batches)
		}
	})
	t.Run("send failure is not a join failure", func(t *testing.T) {
		f := newFix(t)
		f.sender.err = errors.New("down")
		f.gwRows = [][]map[string]any{one, two}
		if status, _ := replyOf(t, f.event(joinEv(testPK, "realtime:r", map[string]any{}))); status != "ok" {
			t.Fatal("a failed fanout send must not fail the join")
		}
	})
}

func TestDiffFanout(t *testing.T) {
	k := topicKey{"t", false}
	mk := func(n int) map[topicKey][]gateway {
		var g []gateway
		for i := 0; i < n; i++ {
			g = append(g, gateway{ID: fmt.Sprint("g", i)})
		}
		return map[topicKey][]gateway{k: g}
	}
	for _, tc := range []struct {
		prev, cur int
		mode      string
	}{{0, 1, ""}, {1, 1, ""}, {1, 2, "serve"}, {2, 3, ""}, {3, 2, ""}, {2, 1, "local"}, {1, 0, ""}, {2, 0, ""}, {0, 2, "serve"}} {
		got := diffFanout(mk(tc.prev), mk(tc.cur), []topicKey{k})
		switch {
		case tc.mode == "" && len(got) != 0, tc.mode != "" && (len(got) != 1 || got[0].mode != tc.mode):
			t.Errorf("%d->%d: got %+v want %q", tc.prev, tc.cur, got, tc.mode)
		}
	}
}

func TestWithTopicLockDedupesAndIgnoresHost(t *testing.T) {
	f := newFix(t)
	var keys []string
	f.db.handler = func(sql string, args []any) ([]map[string]any, error) {
		if sql == sqlLockTopics {
			keys = args[0].([]string)
		}
		return nil, nil
	}
	ctx := withHost(context.Background(), "a.example.com")
	err := f.e.s.withTopicLock(ctx, []topicKey{{"t2", true}, {"t1", false}, {"t2", true}}, func(domain.Tx) error { return nil })
	if err != nil || len(keys) != 2 || !strings.HasPrefix(keys[0], "false:") || keys[0] > keys[1] {
		t.Fatalf("keys %q err %v", keys, err)
	}
	f.db.handler = nil
	n := f.db.ran(sqlLockTopics)
	if err := f.e.s.withTopicLock(ctx, nil, func(domain.Tx) error { return nil }); err != nil || f.db.ran(sqlLockTopics) != n {
		t.Fatal("empty topic list must not lock")
	}
	want := errors.New("fn failed")
	if err := f.e.s.withTopicLock(ctx, []topicKey{{"t", false}}, func(domain.Tx) error { return want }); !errors.Is(err, want) {
		t.Fatalf("err %v", err)
	}
	if f.db.rollbacks != 1 {
		t.Fatal("fn error must roll back")
	}
}

func TestDisconnect(t *testing.T) {
	t.Run("no rows", func(t *testing.T) {
		f := newFix(t)
		res := f.event(realtime.Event{V: 1, Kind: "disconnect", Conn: "c1", Reason: "client_close"})
		if len(res.Messages) != 0 || f.db.ran(sqlDeleteSubs) != 0 {
			t.Fatal("nothing to delete")
		}
	})
	t.Run("deletes every topic", func(t *testing.T) {
		f := newFix(t)
		f.connTopics = []map[string]any{{"topic": "realtime:b", "private": true}, {"topic": "realtime:a", "private": false}}
		f.deleted = []map[string]any{
			{"conn_id": "c1", "topic": "realtime:b", "private": true, "join_ref": "2"},
			{"conn_id": "c1", "topic": "realtime:a", "private": false, "join_ref": "1"},
		}
		f.leaveRows([]map[string]any{
			{"conn_id": "c1", "topic": "realtime:b", "key": "kb", "phx_ref": "rb", "meta": `{}`},
			{"conn_id": "c1", "topic": "realtime:a", "key": "ka", "phx_ref": "ra", "meta": `{}`},
		})
		res := f.event(realtime.Event{V: 1, Kind: "disconnect", Conn: "c1", Gateway: realtime.GatewayRef{ID: "gw1"}})
		got := map[string][]string{}
		for _, m := range diffsOf(t, res) {
			got[m.To[0].Topic] = leaveKeys(t, m)
		}
		if f.db.ran(sqlDeleteSubs) != 1 || f.db.commits < 2 || fmt.Sprint(got) != "map[realtime:a:[ka] realtime:b:[kb]]" {
			t.Fatalf("leaves %v commits %d", got, f.db.commits)
		}
	})
}

func (f *fix) leaveRows(presence []map[string]any) {
	prev := f.db.handler
	f.db.handler = func(sql string, args []any) ([]map[string]any, error) {
		switch sql {
		case sqlDeletePresence:
			return presence, nil
		case sqlPresenceLeaveRecipients:
			var rows []map[string]any
			for _, topic := range args[0].([]string) {
				rows = append(rows, map[string]any{"topic": topic, "private": topic == "realtime:b", "conn_id": "peer", "join_ref": "7"})
			}
			return rows, nil
		case sqlRecipientGateways:
			var rows []map[string]any
			for _, topic := range []string{"realtime:r", "realtime:a", "realtime:b"} {
				rows = append(rows, map[string]any{"conn_id": "peer", "topic": topic, "gateway_id": "gw1", "url": "http://gw1"})
			}
			return rows, nil
		}
		return prev(sql, args)
	}
}

func diffsOf(t testing.TB, res realtime.Result) []realtime.Outbound {
	t.Helper()
	var out []realtime.Outbound
	for _, m := range res.Messages {
		if m.Event == "presence_diff" {
			out = append(out, m)
		}
	}
	return out
}

func leaveKeys(t testing.TB, m realtime.Outbound) []string {
	t.Helper()
	var d struct {
		Leaves map[string]json.RawMessage `json:"leaves"`
	}
	if err := json.Unmarshal(m.Data, &d); err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(d.Leaves))
}

func TestLeaveEmitsPresenceDiff(t *testing.T) {
	cases := map[string]func(*fix) realtime.Event{
		"disconnect": func(f *fix) realtime.Event {
			f.connTopics = []map[string]any{{"topic": "realtime:r", "private": false}}
			return realtime.Event{V: 1, Kind: "disconnect", Conn: "c1", Gateway: realtime.GatewayRef{ID: "gw1"}}
		},
		"phx_leave frame": func(f *fix) realtime.Event {
			f.sub = subRowFor("realtime:r", "1", "anon", "", false, nil)
			return frameEv("frame", testPK, "phx_leave", "realtime:r", "1", "3", map[string]any{})
		},
	}
	for name, ev := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFix(t)
			f.deleted = []map[string]any{{"conn_id": "c1", "topic": "realtime:r", "private": false, "join_ref": "1"}}
			f.leaveRows([]map[string]any{{"conn_id": "c1", "topic": "realtime:r", "key": "k", "phx_ref": "ref1", "meta": `{"a":1}`}})
			diffs := diffsOf(t, f.event(ev(f)))
			if len(diffs) != 1 || len(diffs[0].To) != 1 || diffs[0].To[0].Conn != "peer" || diffs[0].To[0].JoinRef != "7" {
				t.Fatalf("diffs %+v", diffs)
			}
			var d struct {
				Leaves map[string]struct {
					Metas []map[string]any `json:"metas"`
				} `json:"leaves"`
			}
			if err := json.Unmarshal(diffs[0].Data, &d); err != nil {
				t.Fatal(err)
			}
			metas := d.Leaves["k"].Metas
			if len(metas) != 1 || metas[0]["a"] != float64(1) || metas[0]["phx_ref"] != "ref1" {
				t.Fatalf("leaves %s", diffs[0].Data)
			}
		})
	}
}

func TestLeaveWithoutPresenceSendsNoDiff(t *testing.T) {
	f := newFix(t)
	f.connTopics = []map[string]any{{"topic": "realtime:r", "private": false}}
	f.deleted = []map[string]any{{"conn_id": "c1", "topic": "realtime:r", "private": false, "join_ref": "1"}}
	res := f.event(realtime.Event{V: 1, Kind: "disconnect", Conn: "c1", Gateway: realtime.GatewayRef{ID: "gw1"}})
	if len(res.Messages) != 0 || f.db.ran(sqlPresenceLeaveRecipients) != 0 {
		t.Fatalf("no presence row, no diff: %+v", res.Messages)
	}
}

func TestDuplicateJoinReplacesAndClosesOld(t *testing.T) {
	f := newFix(t)
	withPresence := map[string]any{"join_ref": "OLD", "private": false, "presence": map[string]any{"key": "k", "phx_ref": "r", "meta": map[string]any{}}}
	f.joinOld = withPresence
	prev := f.db.handler
	f.db.handler = func(sql string, args []any) ([]map[string]any, error) {
		switch sql {
		case sqlPresenceLeaveRecipients:
			return []map[string]any{{"topic": "realtime:r", "private": false, "conn_id": "peer", "join_ref": "7"}}, nil
		case sqlRecipientGateways:
			return []map[string]any{{"conn_id": "peer", "topic": "realtime:r", "gateway_id": "gw1", "url": "http://gw1"}}, nil
		}
		return prev(sql, args)
	}
	res := f.event(joinEv(testPK, "realtime:r", map[string]any{}))
	got := events(res)
	if got[0] != "phx_close" || res.Messages[0].To[0].JoinRef != "OLD" || got[1] != "phx_reply" || got[len(got)-1] != "presence_diff" {
		t.Fatalf("got %v", got)
	}
	f.joinOld = map[string]any{"join_ref": "OLD", "private": false}
	n := f.db.ran(sqlPresenceLeaveRecipients)
	f.event(joinEv(testPK, "realtime:r", map[string]any{}))
	if f.db.ran(sqlPresenceLeaveRecipients) != n {
		t.Fatal("a rejoin that dropped no presence row must not send a leave diff")
	}
	f.joinOld = map[string]any{"join_ref": "1", "private": false}
	res = f.event(joinEv(testPK, "realtime:r", map[string]any{}))
	if events(res)[0] != "phx_reply" {
		t.Fatal("rejoin with the same join_ref must not close the new join")
	}
}

func TestRejoinLeaveDiffSkipsTheRejoiner(t *testing.T) {
	f := newFix(t)
	f.joinOld = map[string]any{"join_ref": "OLD", "private": false, "presence": map[string]any{"key": "k", "phx_ref": "r", "meta": map[string]any{"a": 1}}}
	prev := f.db.handler
	f.db.handler = func(sql string, args []any) ([]map[string]any, error) {
		switch sql {
		case sqlPresenceLeaveRecipients:
			return []map[string]any{
				{"topic": "realtime:r", "private": false, "conn_id": "c1", "join_ref": "1"},
				{"topic": "realtime:r", "private": false, "conn_id": "peer", "join_ref": "7"},
			}, nil
		case sqlRecipientGateways:
			return []map[string]any{
				{"conn_id": "c1", "topic": "realtime:r", "gateway_id": "gw1", "url": "http://gw1"},
				{"conn_id": "peer", "topic": "realtime:r", "gateway_id": "gw2", "url": "http://gw2"},
			}, nil
		}
		return prev(sql, args)
	}
	res := f.event(joinEv(testPK, "realtime:r", map[string]any{}))
	if got := events(res); fmt.Sprint(got) != "[phx_close phx_reply]" {
		t.Fatalf("the rejoiner must not get its own leave diff: %v", got)
	}
	b := f.sender.batches["http://gw2"]
	if len(b) != 1 || len(b[0].Messages) != 1 || b[0].Messages[0].Event != "presence_diff" {
		t.Fatalf("the peer must get one presence_diff: %+v", f.sender.batches)
	}
}

func TestHeartbeatReply(t *testing.T) {
	f := newFix(t)
	res := f.event(frameEv("frame", testPK, "heartbeat", "phoenix", "", "7", map[string]any{}))
	if status, _ := replyOf(t, res); status != "ok" {
		t.Fatal("heartbeat")
	}
}

func TestBroadcastFrameReachesBroadcast(t *testing.T) {
	f := newBcFix(t, false)
	res := f.event(bcEv(bcast("e", map[string]any{"a": 1}, nil)))
	if len(f.recipArg) != 1 || len(broadcastsTo(res)) == 0 {
		t.Fatalf("recipient queries=%d messages=%v", len(f.recipArg), events(res))
	}
	if a := f.recipArg[0]; a[0].([]string)[0] != "realtime:room" || a[3] != "c1" {
		t.Fatalf("onBroadcast saw sub %v, want topic realtime:room conn c1", a)
	}
	if res := f.event(frameEv("frame", testPK, "unhandled", "realtime:room", "1", "4", map[string]any{})); len(res.Messages) != 0 {
		t.Fatal("unhandled events on a joined channel are ignored")
	}
	if len(f.recipArg) != 1 {
		t.Fatal("an unhandled event must not reach broadcast")
	}
}

func TestRouteSplitsCallerShare(t *testing.T) {
	f := newFix(t)
	ctx := withHost(context.Background(), "h.example.com")
	msgs := []routedMsg{{
		Event: "broadcast", Data: json.RawMessage(`{"event":"e"}`),
		To: []Target{
			{Recipient: realtime.Recipient{Conn: "a", Topic: "realtime:r", JoinRef: "1"}, GatewayID: "gw1", URL: "http://gw1"},
			{Recipient: realtime.Recipient{Conn: "b", Topic: "realtime:r", JoinRef: "1"}, GatewayID: "gw2", URL: "http://gw2"},
			{Recipient: realtime.Recipient{Conn: "c", Topic: "realtime:r", JoinRef: "1"}, GatewayID: "gw2", URL: "http://gw2"},
		},
	}}
	mine := f.e.s.r.route(ctx, "gw1", msgs)
	if len(mine) != 1 || len(mine[0].To) != 1 || mine[0].To[0].Conn != "a" {
		t.Fatalf("mine=%+v", mine)
	}
	b := f.sender.batches["http://gw2"]
	if len(b) != 1 || b[0].Host != "h.example.com" || len(b[0].Messages) != 1 || len(b[0].Messages[0].To) != 2 || string(b[0].Messages[0].Data) != `{"event":"e"}` {
		t.Fatalf("sent %+v", f.sender.batches)
	}
	if _, ok := f.sender.batches["http://gw1"]; ok {
		t.Fatal("caller share must not be sent")
	}
}

func TestRouteEdges(t *testing.T) {
	f := newFix(t)
	ctx := context.Background()
	if mine := f.e.s.r.route(ctx, "gw1", nil); mine != nil {
		t.Fatalf("nil msgs: %v", mine)
	}
	if mine := f.e.s.r.route(ctx, "gw1", []routedMsg{{Event: "x"}}); len(mine) != 0 || len(f.sender.batches) != 0 {
		t.Fatal("message without recipients must vanish")
	}
	f.sender.err = errors.New("down")
	msgs := []routedMsg{{Event: "x", To: []Target{{Recipient: realtime.Recipient{Conn: "z"}, GatewayID: "gw9", URL: "http://gw9"}}}}
	f.e.s.r.route(ctx, "gw1", msgs)
	var prom strings.Builder
	f.e.s.d.Metrics.WriteProm(&prom)
	if !strings.Contains(prom.String(), `reason="http"} 1`) {
		t.Fatalf("send failure must be counted, not returned: %s", prom.String())
	}
}

func TestRouteBoundsConcurrency(t *testing.T) {
	f := newFix(t)
	f.sender.hold = 5 * time.Millisecond
	var to []Target
	for i := 0; i < 60; i++ {
		id := fmt.Sprint("gw", i+10)
		to = append(to, Target{Recipient: realtime.Recipient{Conn: id}, GatewayID: id, URL: "http://" + id})
	}
	f.e.s.r.route(context.Background(), "gw1", []routedMsg{{Event: "x", To: to}})
	if len(f.sender.batches) != 60 || f.sender.maxSeen > maxConcurrentSends || f.sender.maxSeen < 2 {
		t.Fatalf("batches=%d maxSeen=%d", len(f.sender.batches), f.sender.maxSeen)
	}
}

func TestRouteStopsQueueingWhenCtxEnds(t *testing.T) {
	f := newFix(t)
	release := make(chan struct{})
	f.sender.onSend = func() { <-release }
	var to []Target
	for i := 0; i < maxConcurrentSends+8; i++ {
		id := fmt.Sprint("gw", i+10)
		to = append(to, Target{Recipient: realtime.Recipient{Conn: id}, GatewayID: id, URL: "http://" + id})
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.e.s.r.route(ctx, "gw1", []routedMsg{{Event: "x", To: to}})
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.sender.mu.Lock()
		n := f.sender.active
		f.sender.mu.Unlock()
		if n == maxConcurrentSends {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d sends started", n)
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	close(release)
	<-done
	if len(f.sender.batches) != maxConcurrentSends {
		t.Fatalf("sent %d batches, want %d", len(f.sender.batches), maxConcurrentSends)
	}
	var prom strings.Builder
	f.e.s.d.Metrics.WriteProm(&prom)
	if !strings.Contains(prom.String(), `reason="http"} 8`) {
		t.Fatalf("unsent jobs must be counted: %s", prom.String())
	}
}

func TestRouteUnknownConnIsDroppedBeforeRouteReturns(t *testing.T) {
	f := newFix(t)
	f.sender.unknown = []string{"ghost1", "ghost2", "ghost3"}
	f.connTopics = []map[string]any{{"conn_id": "ghost1", "topic": "realtime:r", "private": false}, {"conn_id": "ghost2", "topic": "realtime:r", "private": false}}
	f.deleted = []map[string]any{{"conn_id": "ghost1", "topic": "realtime:r", "private": false, "join_ref": "1"}}
	msgs := []routedMsg{{Event: "x", To: []Target{{Recipient: realtime.Recipient{Conn: "ghost1"}, GatewayID: "gw2", URL: "http://gw2"}}}}
	f.e.s.r.route(withHost(context.Background(), "h"), "gw1", msgs)
	if f.db.ran(sqlDeleteSubs) != 1 {
		t.Fatalf("rows of unknown conns must be deleted before route returns: %d", f.db.ran(sqlDeleteSubs))
	}
	if f.db.ran(sqlLockTopics) != 1 || f.db.ran(sqlConnsTopics) != 1 {
		t.Fatalf("all unknown conns must share one lock tx and one lookup: lock=%d lookup=%d", f.db.ran(sqlLockTopics), f.db.ran(sqlConnsTopics))
	}
}

func TestRouteUsesLocalSenderForLocalGateway(t *testing.T) {
	f := newFix(t)
	local, remote := &fakeSender{}, &fakeSender{}
	f.e.s.d.LocalSender, f.e.s.d.Remote, f.e.s.d.Local = local, remote, realtime.GatewayRef{ID: "gw2"}
	to := []Target{
		{Recipient: realtime.Recipient{Conn: "a"}, GatewayID: "gw2", URL: "http://gw2"},
		{Recipient: realtime.Recipient{Conn: "b"}, GatewayID: "gw3", URL: "http://gw3"},
	}
	f.e.s.r.route(context.Background(), "gw1", []routedMsg{{Event: "x", To: to}})
	if len(local.batches["http://gw2"]) != 1 || len(remote.batches["http://gw3"]) != 1 || len(local.batches) != 1 || len(remote.batches) != 1 {
		t.Fatalf("local=%v remote=%v", local.batches, remote.batches)
	}
}

func TestAccessTokenStaleJoinRefDoesNotGrant(t *testing.T) {
	f := newFix(t)
	f.db.execRows = map[string]int64{sqlUpdateIdentity: 0}
	f.sub = subRowFor("realtime:r", "1", "authenticated", testUA, false, map[string]any{"sub": testUA})
	res := f.event(frameEv("frame", testPK, "access_token", "realtime:r", "1", "9", map[string]any{"access_token": f.userToken(testUB, time.Hour)}))
	if status, resp := replyOf(t, res); status != "error" || resp["reason"] != "unmatched topic" || len(res.Channels) != 0 {
		t.Fatalf("0 rows updated must not send a grant: %v %v", res.Messages, res.Channels)
	}
}

func TestJoinAuthorizesBeforeTakingTopicLock(t *testing.T) {
	f := newFix(t)
	f.event(joinEv(testPK, "realtime:r", map[string]any{"config": map[string]any{"private": true}}))
	var order []string
	prev := f.db.handler
	f.db.handler = func(sql string, args []any) ([]map[string]any, error) {
		switch sql {
		case sqlAuthorize:
			order = append(order, "authorize")
		case sqlJoin:
			order = append(order, "join")
		}
		return prev(sql, args)
	}
	f.event(joinEv(testPK, "realtime:r", map[string]any{"config": map[string]any{"private": true}}))
	if fmt.Sprint(order) != "[authorize join]" {
		t.Fatalf("authorize must run before the lock tx opens: %v", order)
	}
}

func TestRouteGroupsByTargetHost(t *testing.T) {
	f := newFix(t)
	to := func(conn, gw, host string) Target {
		return Target{Recipient: realtime.Recipient{Conn: conn, Topic: "realtime:r", JoinRef: "1"}, GatewayID: gw, URL: "http://" + gw, Host: host}
	}
	msgs := []routedMsg{{Event: "x", To: []Target{
		to("own", "gw1", "w.example.com"), to("sib", "gw1", "a.example.com"),
		to("p", "gw2", "a.example.com"), to("q", "gw2", "b.example.com"), to("legacy", "gw2", ""),
	}}}
	mine := f.e.s.r.route(withHost(context.Background(), "w.example.com"), "gw1", msgs)
	if len(mine) != 1 || len(mine[0].To) != 1 || mine[0].To[0].Conn != "own" {
		t.Fatalf("caller share must hold only its own host: %+v", mine)
	}
	hosts := map[string][]string{}
	for url, bs := range f.sender.batches {
		for _, b := range bs {
			for _, m := range b.Messages {
				for _, r := range m.To {
					hosts[r.Conn] = append(hosts[r.Conn], url+"@"+b.Host)
				}
			}
		}
	}
	want := map[string]string{"sib": "http://gw1@a.example.com", "p": "http://gw2@a.example.com", "q": "http://gw2@b.example.com", "legacy": "http://gw2@w.example.com"}
	for c, w := range want {
		if len(hosts[c]) != 1 || hosts[c][0] != w {
			t.Errorf("%s: got %v want %s", c, hosts[c], w)
		}
	}
}

func TestSendFanoutReachesEveryHostOfAGateway(t *testing.T) {
	f := newFix(t)
	ch := fanoutChange{key: topicKey{"realtime:r", false}, mode: "serve", gws: []gateway{
		{ID: "gw1", URL: "http://gw1", Hosts: []string{"a.example.com", "b.example.com"}},
		{ID: "gw2", URL: "http://gw2", Hosts: []string{"a.example.com", "b.example.com"}},
	}}
	f.e.s.r.sendFanout(withHost(context.Background(), "a.example.com"), "gw1", []fanoutChange{ch})
	var got []string
	for url, bs := range f.sender.batches {
		for _, b := range bs {
			got = append(got, url+"@"+b.Host)
		}
	}
	slices.Sort(got)
	want := []string{"http://gw1@b.example.com", "http://gw2@a.example.com", "http://gw2@b.example.com"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestDeliverFromKeepsBinaryFlag(t *testing.T) {
	f := newFix(t)
	prev := f.db.handler
	f.db.handler = func(sql string, args []any) ([]map[string]any, error) {
		if sql == sqlRecipientGateways {
			return []map[string]any{{"conn_id": "c2", "topic": "realtime:r", "gateway_id": "gw2", "url": "http://gw2", "host": "h.example.com"}}, nil
		}
		return prev(sql, args)
	}
	out := realtime.Outbound{Event: "broadcast", Data: json.RawMessage(`{}`), BinaryB64: "AQI=", Binary: true,
		To: []realtime.Recipient{{Conn: "c2", Topic: "realtime:r", JoinRef: "1"}}}
	f.e.s.r.deliverFrom(withHost(context.Background(), "h.example.com"), "gw1", []realtime.Outbound{out})
	b := f.sender.batches["http://gw2"]
	if len(b) != 1 || len(b[0].Messages) != 1 || !b[0].Messages[0].Binary || b[0].Messages[0].BinaryB64 != "AQI=" {
		t.Fatalf("binary flag lost: %+v", b)
	}
}

func (t *fakeTx) DrainCommit(context.Context) ([]domain.Captured, []domain.Gen, error) {
	return nil, nil, errors.New("not supported")
}

func TestRouteCountsAuthFailuresAsUnauthorized(t *testing.T) {
	for _, tc := range []struct {
		code   int
		reason string
	}{{401, "unauthorized"}, {403, "unauthorized"}, {500, "http"}} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			f := newFix(t)
			f.sender.err = &realtime.StatusError{Code: tc.code}
			to := []Target{{Recipient: realtime.Recipient{Conn: "c"}, GatewayID: "gw2", URL: "http://gw2"}}
			f.e.s.r.route(context.Background(), "gw1", []routedMsg{{Event: "x", To: to}})
			var sb strings.Builder
			f.e.s.d.Metrics.WriteProm(&sb)
			want := fmt.Sprintf("instancez_realtime_send_errors_total{reason=%q} 1\n", tc.reason)
			if !strings.Contains(sb.String(), want) {
				t.Fatalf("metrics missing %q:\n%s", want, sb.String())
			}
			if strings.Count(sb.String(), "instancez_realtime_send_errors_total{") != 1 {
				t.Fatalf("want exactly one error series:\n%s", sb.String())
			}
		})
	}
}
