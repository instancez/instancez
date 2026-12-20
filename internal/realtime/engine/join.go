package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

type JoinConfig struct {
	Broadcast struct {
		Ack              bool            `json:"ack"`
		Self             bool            `json:"self"`
		ReplicationReady bool            `json:"replication_ready"`
		Replay           json.RawMessage `json:"replay"`
	} `json:"broadcast"`
	Presence struct {
		Key     json.RawMessage `json:"key"`
		Enabled bool            `json:"enabled"`
	} `json:"presence"`
	PostgresChanges        []json.RawMessage `json:"postgres_changes"`
	PostgresChangesOptions struct {
		Wait bool `json:"wait"`
	} `json:"postgres_changes_options"`
	Private bool `json:"private"`
}

type Sub struct {
	Conn, Topic, SubTopic, JoinRef, Vsn, GatewayID, Boot, Host string
	Private                                                    bool
	Self, Ack, CanWrite, CanPersist                            bool
	Session                                                    domain.Session
	Claims                                                     map[string]any
	TokenExp                                                   *time.Time
}

type Join struct {
	Sub   Sub
	Cfg   JoinConfig
	Grant *realtime.Grant
	Reply map[string]any
	After []realtime.Outbound
	Fail  *JoinFail
}

type JoinFail struct {
	Reason    string
	Permanent bool
}

type (
	FrameHandler func(ctx context.Context, s Sub, f realtime.Frame) (realtime.Result, error)
	LeaveHook    func(ctx context.Context, tx domain.Tx, deleted []DeletedSub) []realtime.Outbound
)

type DeletedSub struct {
	Topic    string
	Private  bool
	Conn     string
	JoinRef  string
	Presence *PresenceRow
}

type PresenceRow struct {
	Key    string          `json:"key"`
	PhxRef string          `json:"phx_ref"`
	Meta   json.RawMessage `json:"meta"`
}

type joinPayload struct {
	Config      JoinConfig `json:"config"`
	AccessToken string     `json:"access_token"`
}

// joinFailure is a client-facing join error; permanent ones are followed by phx_close.
type joinFailure struct {
	reason    string
	permanent bool
	metric    string
}

func (f *joinFailure) Error() string { return f.reason }

func validateTopic(topic string) string {
	sub, ok := strings.CutPrefix(topic, "realtime:")
	switch {
	case !ok:
		return "InvalidTopic: topic must start with `realtime:`"
	case sub == "":
		return "InvalidTopic: topic name is empty"
	case len(topic) > 255:
		return "InvalidTopic: topic exceeds 255 bytes"
	case !utf8.ValidString(topic):
		return "InvalidTopic: topic is not valid UTF-8"
	case strings.ContainsRune(topic, 0):
		return "InvalidTopic: topic contains a NUL byte"
	}
	return ""
}

type joinOutcome struct {
	oldJoinRef string
	dup        bool
	leaveOut   []realtime.Outbound
	join       *Join
	changes    []fanoutChange
}

func (e *Engine) join(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
	c := chanOf(ev)
	res, err := e.doJoin(ctx, ev, c)
	var jf *joinFailure
	switch {
	case errors.As(err, &jf):
		e.d.Metrics.Inc("instancez_realtime_joins_total", jf.metric)
		e.d.Logger.Warn("join denied", "host", ev.Host, "conn_id", ev.Conn, "topic", c.topic, "reason", jf.metric)
		msgs := []realtime.Outbound{replyError(c, jf.reason)}
		if jf.permanent {
			msgs = append(msgs, closeMsg(c))
		}
		return realtime.Result{Messages: msgs}, nil
	case err != nil:
		e.d.Metrics.Inc("instancez_realtime_joins_total", "error")
		return realtime.Result{}, err
	}
	e.d.Metrics.Inc("instancez_realtime_joins_total", "ok")
	e.d.Logger.Info("join ok", "host", ev.Host, "conn_id", ev.Conn, "topic", c.topic)
	return res, nil
}

func (e *Engine) doJoin(ctx context.Context, ev realtime.Event, c chanID) (realtime.Result, error) {
	f := ev.Frame
	if r := validateTopic(f.Topic); r != "" {
		return realtime.Result{}, &joinFailure{reason: r, permanent: true, metric: "invalid"}
	}
	var p joinPayload
	if len(f.Payload) > 0 && string(f.Payload) != "null" {
		if err := json.Unmarshal(f.Payload, &p); err != nil {
			return realtime.Result{}, &joinFailure{reason: "InvalidJoinPayload: malformed join payload", permanent: true, metric: "invalid"}
		}
	}
	id, err := e.identify(ctx, ev.APIKey, p.AccessToken)
	if err != nil {
		return realtime.Result{}, authToJoinFailure(err)
	}
	if !p.Config.Private && !e.realtimeConfig().PublicChannelsEnabled() {
		return realtime.Result{}, &joinFailure{reason: "PrivateOnly: This project only allows private channels", permanent: true, metric: "unauthorized"}
	}
	sub := Sub{
		Conn: ev.Conn, Topic: f.Topic, SubTopic: subTopic(f.Topic), JoinRef: c.joinRef, Vsn: ev.Vsn,
		GatewayID: ev.Gateway.ID, Boot: ev.Gateway.Boot, Host: ev.Host, Private: p.Config.Private,
		Session: id.session, Claims: id.claims,
	}
	if id.exp > 0 {
		t := time.Unix(id.exp, 0)
		sub.TokenExp = &t
	}

	key, err := PresenceKey(p.Config.Presence.Key)
	if err != nil {
		if p.Config.Presence.Enabled {
			return realtime.Result{}, &joinFailure{reason: err.Error(), permanent: true, metric: "invalid"}
		}
		if key, err = PresenceKey(nil); err != nil {
			return realtime.Result{}, err
		}
	}
	p.Config.Presence.Key = mustJSON(key)

	lim := e.limits()
	caps := publicCaps
	// ponytail: authorize runs before the cap check, so an over-cap private join costs one RLS authorize.
	if sub.Private {
		if caps, err = e.authorizeChannel(ctx, sub, p.Config.Presence.Enabled); err != nil {
			return realtime.Result{}, err
		}
		if !caps.canJoin() {
			// ponytail: a failed rejoin keeps the old row; the lease sweep cleans it.
			return realtime.Result{}, &joinFailure{
				reason:    "Unauthorized: You do not have permissions to read from this Channel topic: " + sub.SubTopic,
				permanent: true, metric: "unauthorized",
			}
		}
	}

	bp, err := e.planBindings(p.Config)
	if err != nil {
		return realtime.Result{}, err
	}
	var out joinOutcome
	err = e.withTx(ctx, serviceSession, func(tx domain.Tx) error {
		var ierr error
		out, ierr = e.joinTx(ctx, tx, ev, sub, p, id, caps, lim, bp)
		return ierr
	})
	if err != nil {
		return realtime.Result{}, err
	}
	e.sendFanout(ctx, ev.Gateway.ID, out.changes)

	j := out.join
	var msgs []realtime.Outbound
	if out.dup && out.oldJoinRef != c.joinRef {
		msgs = append(msgs, closeMsg(chanID{conn: c.conn, topic: c.topic, joinRef: out.oldJoinRef}))
	}
	msgs = append(msgs, reply(c, "ok", j.Reply))
	for _, m := range j.After {
		if len(m.To) == 0 {
			m.To = c.noRef().to()
		}
		msgs = append(msgs, m)
	}
	msgs = append(msgs, e.deliverFrom(ctx, ev.Gateway.ID, out.leaveOut)...)
	chans := []realtime.ChannelOp{{Op: "set", Conn: c.conn, Topic: c.topic, JoinRef: c.joinRef, Grant: j.Grant}}
	chans = append(chans, callerFanoutOps(ev.Gateway.ID, out.changes)...)
	return realtime.Result{Messages: msgs, Channels: chans}, nil
}

func (c chanID) noRef() chanID { c.ref = ""; return c }

// joinArgs is the realtime._join argument; the function owns the locking, writes and reads.
type joinArgs struct {
	ConnID           string          `json:"conn_id"`
	Topic            string          `json:"topic"`
	Private          bool            `json:"private"`
	JoinRef          string          `json:"join_ref"`
	GatewayID        string          `json:"gateway_id"`
	Boot             string          `json:"boot"`
	URL              string          `json:"url"`
	Vsn              string          `json:"vsn"`
	Role             string          `json:"role"`
	UserID           string          `json:"user_id"`
	Email            string          `json:"email"`
	Claims           json.RawMessage `json:"claims"`
	TokenExp         int64           `json:"token_exp"`
	Self             bool            `json:"self"`
	Ack              bool            `json:"ack"`
	PresenceEnabled  bool            `json:"presence_enabled"`
	PresenceKey      string          `json:"presence_key"`
	CanRead          bool            `json:"can_read"`
	CanWrite         bool            `json:"can_write"`
	CanPersist       bool            `json:"can_persist"`
	CanPresenceRead  bool            `json:"can_presence_read"`
	CanPresenceWrite bool            `json:"can_presence_write"`
	Host             string          `json:"host"`
	LeaseMS          int64           `json:"lease_ms"`
	MaxChannels      int             `json:"max_channels"`
	WantState        bool            `json:"want_state"`
	Bindings         json.RawMessage `json:"bindings"`
}

type joinRow struct {
	Limit bool `json:"limit"`
	Old   *struct {
		JoinRef  string       `json:"join_ref"`
		Private  bool         `json:"private"`
		Presence *PresenceRow `json:"presence"`
	} `json:"old"`
	Prev  []liveRow     `json:"prev"`
	Cur   []liveRow     `json:"cur"`
	State []PresenceRow `json:"state"`
}

func (e *Engine) joinTx(ctx context.Context, tx domain.Tx, ev realtime.Event, sub Sub, p joinPayload, id identity, caps channelCaps, lim realtime.Limits, bp bindingsPlan) (joinOutcome, error) {
	var out joinOutcome
	c := chanOf(ev)
	key := TopicKey{sub.Topic, sub.Private}
	wantState := p.Config.Presence.Enabled && caps.PresenceRead

	args, err := json.Marshal(joinArgs{
		ConnID: sub.Conn, Topic: sub.Topic, Private: sub.Private, JoinRef: sub.JoinRef,
		GatewayID: sub.GatewayID, Boot: sub.Boot, URL: ev.Gateway.URL, Vsn: ev.Vsn,
		Role: sub.Session.Role, UserID: sub.Session.UserID, Email: sub.Session.Email,
		Claims: json.RawMessage(claimsJSON(sub.Claims)), TokenExp: id.exp,
		Self: p.Config.Broadcast.Self, Ack: p.Config.Broadcast.Ack,
		PresenceEnabled: p.Config.Presence.Enabled, PresenceKey: presenceKey(p.Config.Presence.Key),
		CanRead: caps.Read, CanWrite: caps.Write, CanPersist: caps.Persist,
		CanPresenceRead: caps.PresenceRead, CanPresenceWrite: caps.PresenceWrite,
		Host: sub.Host, LeaseMS: e.d.LeaseTTL.Milliseconds(), MaxChannels: lim.ChannelsPerConnection,
		WantState: wantState, Bindings: bp.json(),
	})
	if err != nil {
		return out, err
	}
	rows, err := tx.Query(ctx, sqlJoin, string(args))
	if err != nil {
		return out, err
	}
	if len(rows) == 0 {
		return out, errors.New("realtime._join returned no row")
	}
	var r joinRow
	if err := json.Unmarshal([]byte(str(rows[0]["r"])), &r); err != nil {
		return out, fmt.Errorf("realtime._join result: %w", err)
	}
	if r.Limit {
		e.d.Metrics.Inc("instancez_realtime_rate_limited_total", "channels")
		return out, &joinFailure{reason: "ChannelRateLimitReached: Too many channels", metric: "limit"}
	}
	cur := groupGateways(r.Cur)
	out.changes = diffFanout(groupGateways(r.Prev), cur, []TopicKey{key})
	if r.Old != nil {
		out.dup, out.oldJoinRef = true, r.Old.JoinRef
		if r.Old.Presence != nil {
			deleted := []DeletedSub{{Topic: sub.Topic, Private: r.Old.Private, Conn: sub.Conn, JoinRef: r.Old.JoinRef, Presence: r.Old.Presence}}
			out.leaveOut = withoutConn(e.runLeaveHooks(ctx, tx, deleted), sub.Conn, sub.Topic)
		}
	}

	j := &Join{
		Sub: sub, Cfg: p.Config, Reply: map[string]any{},
		Grant: &realtime.Grant{
			Private: sub.Private, Read: caps.Read, Write: caps.Write, Presence: p.Config.Presence.Enabled,
			Self: p.Config.Broadcast.Self, Ack: p.Config.Broadcast.Ack, Exp: id.exp, Vsn: ev.Vsn,
			Fanout: fanoutMode(len(cur[key])), Limits: lim,
		},
	}
	bp.apply(j)
	if wantState {
		j.After = append(j.After, realtime.Outbound{Event: "presence_state", Data: encodeState(r.State)})
	}
	if p.Config.Broadcast.ReplicationReady {
		j.After = append(j.After, systemMsg(c, "ok", "Replication connection established"))
	}
	if err := e.joinReplay(ctx, tx, j); err != nil {
		return out, err
	}
	if j.Fail != nil {
		return out, &joinFailure{reason: j.Fail.Reason, permanent: j.Fail.Permanent, metric: "invalid"}
	}
	sort.SliceStable(j.After, func(a, b int) bool { return afterRank(j.After[a]) < afterRank(j.After[b]) })
	out.join = j
	return out, nil
}

// withoutConn drops the rejoining conn from leave recipients.
func withoutConn(msgs []realtime.Outbound, conn, topic string) []realtime.Outbound {
	var out []realtime.Outbound
	for _, m := range msgs {
		had := len(m.To)
		m.To = slices.DeleteFunc(slices.Clone(m.To), func(r realtime.Recipient) bool { return r.Conn == conn && r.Topic == topic })
		if had == 0 || len(m.To) > 0 {
			out = append(out, m)
		}
	}
	return out
}

func claimsJSON(c map[string]any) string {
	if c == nil {
		return "{}"
	}
	return string(mustJSON(c))
}

func presenceKey(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// afterRank orders join pushes: presence_state, postgres system, replication system, replays.
func afterRank(m realtime.Outbound) int {
	switch m.Event {
	case "presence_state":
		return 0
	case "system":
		var d struct {
			Extension string `json:"extension"`
		}
		_ = json.Unmarshal(m.Data, &d)
		if d.Extension == "postgres_changes" {
			return 1
		}
		return 2
	case "broadcast":
		return 3
	}
	return 4
}

type identity struct {
	session domain.Session
	claims  map[string]any
	exp     int64
}

// authFailure is a client-facing credential error.
type authFailure struct{ reason string }

func (a *authFailure) Error() string { return a.reason }

func authToJoinFailure(err error) error {
	var af *authFailure
	if errors.As(err, &af) {
		return &joinFailure{reason: af.reason, metric: "unauthorized"}
	}
	return err
}

// identify resolves a token or key; a token overrides the socket apikey and never falls back to anon.
func (e *Engine) identify(ctx context.Context, apikey, token string) (identity, error) {
	if app.KeyTier(apikey) == app.KeyNone {
		return identity{}, &authFailure{"Invalid API key"}
	}
	key := apikey
	if token != "" {
		key = ""
	}
	s, claims, err := app.ResolveSession(ctx, e.d.Keys, key, token)
	if err != nil {
		if reason, ok := authReason(err); ok {
			return identity{}, &authFailure{reason}
		}
		return identity{}, err
	}
	return identity{session: s, claims: map[string]any(claims), exp: expUnix(claims)}, nil
}

func authReason(err error) (string, bool) {
	var exp *app.ExpiredError
	switch {
	case errors.As(err, &exp):
		return fmt.Sprintf("InvalidJWTToken: Token has expired %d seconds ago", max(int(exp.Ago.Seconds()), 0)), true
	case errors.Is(err, app.ErrMalformedJWT):
		return "MalformedJWT: The token provided is not a valid JWT", true
	case errors.Is(err, app.ErrBadSignature):
		return "JwtSignatureError: Failed to validate JWT signature", true
	case errors.Is(err, app.ErrMissingClaims):
		return "InvalidJWTToken: Fields `role` and `exp` are required in JWT", true
	case errors.Is(err, app.ErrMissingSub):
		return "InvalidJWTToken: missing sub claim", true
	case errors.Is(err, app.ErrUnsupportedRole):
		return "InvalidJWTToken: unsupported role", true
	case errors.Is(err, app.ErrNoCredentials):
		return "Invalid API key", true
	}
	return "", false
}

func expUnix(claims map[string]any) int64 {
	switch x := claims["exp"].(type) {
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	}
	return 0
}
