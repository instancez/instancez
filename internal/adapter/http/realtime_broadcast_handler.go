package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/engine"
)

const (
	restBodySlack = 64 << 10
	restMaxName   = 255
	restMaxBatch  = 100

	msgUnauthorized = "Unauthorized"
	msgOversize     = "Payload size exceeds tenant limit"
	msgDBDown       = "Realtime was unable to connect to the project database"
	msgPrivateOnly  = "This project only allows private channels"
	msgRateLimit    = "You have exceeded your rate limit"
	msgTooMany      = "Too many messages to broadcast, please reduce the batch size"
)

type rateVerdict int

const (
	rateOK rateVerdict = iota
	rateExceeded
	rateTooMany
)

// restLimiter counts REST messages per wall-clock second for the whole process.
// ponytail: fixed window allows a 2x burst across a boundary; use a token bucket if that matters.
type restLimiter struct {
	mu     sync.Mutex
	now    func() time.Time
	second int64
	count  int
}

func (l *restLimiter) reserve(n, limit int) rateVerdict {
	if limit <= 0 {
		return rateOK
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now
	if l.now != nil {
		now = l.now
	}
	if s := now().Unix(); s != l.second {
		l.second, l.count = s, 0
	}
	switch {
	case l.count >= limit:
		return rateExceeded
	case l.count+n > limit:
		return rateTooMany
	}
	l.count += n
	return rateOK
}

func (r *RealtimeDeps) mountBroadcast(g *gin.RouterGroup, logger *slog.Logger) {
	h := &restBroadcast{rd: r, logger: logger}
	g.POST("/api/broadcast", h.batch)
	g.POST("/api/broadcast/*rest", h.single)
}

type restBroadcast struct {
	rd     *RealtimeDeps
	logger *slog.Logger
}

func message(c *gin.Context, status int, msg string) {
	c.AbortWithStatusJSON(status, gin.H{"message": msg})
}

func invalid(c *gin.Context, field, msg string) {
	c.AbortWithStatusJSON(http.StatusUnprocessableEntity, gin.H{"errors": gin.H{field: []string{msg}}})
}

func validName(s string) bool {
	return len(s) >= 1 && len(s) <= restMaxName && utf8.ValidString(s)
}

// begin authenticates the caller and returns a request context scoped to the host.
func (h *restBroadcast) begin(c *gin.Context) (context.Context, domain.Session, *time.Time, bool) {
	ctx := c.Request.Context()
	if host, err := realtime.NormalizeServeHost(c.Request.Host); err == nil {
		ctx = engine.WithHost(ctx, host)
	}
	bearer := ""
	if v, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer "); ok {
		bearer = v
	}
	sess, exp, err := h.rd.Engine.AuthenticateREST(ctx, c.GetHeader("apikey"), bearer)
	switch {
	case errors.Is(err, engine.ErrUnauthorized):
		message(c, http.StatusUnauthorized, msgUnauthorized)
		return ctx, sess, nil, false
	case err != nil:
		h.logger.Warn("realtime rest auth failed", "err", err)
		message(c, http.StatusServiceUnavailable, msgDBDown)
		return ctx, sess, nil, false
	}
	return ctx, sess, exp, true
}

// readBody reads at most max_payload + 64 KiB, or batchMessages times that for a batch, capped at 16 MiB.
// Oversize answers 422 and reports false.
func (h *restBroadcast) readBody(c *gin.Context, field string, messages int) ([]byte, bool) {
	limit := int64(maxRealtimeBody)
	if mp := h.rd.Engine.Limits().MaxPayload; mp > 0 {
		limit = min(int64(mp)*int64(messages)+restBodySlack, maxRealtimeBody)
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, limit))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			invalid(c, field, msgOversize)
		} else {
			invalid(c, field, "could not read request body")
		}
		return nil, false
	}
	return body, true
}

func (h *restBroadcast) reserve(c *gin.Context, n int) bool {
	switch h.rd.restRate.reserve(n, h.rd.Engine.Limits().MessagesPerSecond) {
	case rateExceeded:
		realtime.Default.Inc("instancez_realtime_rate_limited_total", "messages")
		message(c, http.StatusTooManyRequests, msgRateLimit)
	case rateTooMany:
		realtime.Default.Inc("instancez_realtime_rate_limited_total", "messages")
		message(c, http.StatusTooManyRequests, msgTooMany)
	default:
		return true
	}
	return false
}

// senders resolves one Sub per distinct (topic, private), authorizing private topics once each.
func (h *restBroadcast) senders(ctx context.Context, sess domain.Session, exp *time.Time, keys []engine.TopicKey) (map[engine.TopicKey]*engine.Sub, error) {
	out := make(map[engine.TopicKey]*engine.Sub, len(keys))
	for _, k := range keys {
		if _, ok := out[k]; ok {
			continue
		}
		s := &engine.Sub{
			Topic: "realtime:" + k.Topic, SubTopic: k.Topic, Private: k.Private, Self: true,
			Session: sess, TokenExp: exp, CanWrite: true,
		}
		if k.Private {
			_, w, err := h.rd.Engine.AuthorizeTopic(ctx, *s, nil, []string{"broadcast", "persistence"})
			if err != nil {
				return nil, err
			}
			s.CanWrite, s.CanPersist = w[0], w[1]
		}
		out[k] = s
	}
	return out, nil
}

func (h *restBroadcast) sweep(ctx context.Context) {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.rd.DispatchTimeout)
	defer cancel()
	h.rd.maybeSweep(sctx)
}

type batchMessage struct {
	Topic   string          `json:"topic"`
	Event   string          `json:"event"`
	Payload json.RawMessage `json:"payload"`
	Private bool            `json:"private"`
}

func (h *restBroadcast) batch(c *gin.Context) {
	ctx, sess, exp, ok := h.begin(c)
	if !ok {
		return
	}
	body, ok := h.readBody(c, "messages", restMaxBatch)
	if !ok {
		return
	}
	var req struct {
		Messages []batchMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Messages) == 0 {
		invalid(c, "messages", "must be a non-empty list of messages")
		return
	}
	maxPayload := h.rd.Engine.Limits().MaxPayload
	publicOK := h.rd.Engine.PublicChannelsEnabled()
	keys := make([]engine.TopicKey, len(req.Messages))
	for i, m := range req.Messages {
		if !validName(m.Topic) || !validName(m.Event) || !isJSONObject(m.Payload) {
			invalid(c, "messages", "each message needs a topic, an event and an object payload")
			return
		}
		if maxPayload > 0 && len(m.Payload) > maxPayload {
			invalid(c, "messages", msgOversize)
			return
		}
		keys[i] = engine.TopicKey{Topic: m.Topic, Private: m.Private}
	}
	if !publicOK {
		for _, k := range keys {
			if !k.Private {
				message(c, http.StatusForbidden, msgPrivateOnly)
				return
			}
		}
	}
	if !h.reserve(c, len(req.Messages)) {
		return
	}
	defer h.sweep(ctx)
	subs, err := h.senders(ctx, sess, exp, keys)
	if err != nil {
		h.dbDown(c, err)
		return
	}
	sends := make([]engine.Send, 0, len(req.Messages))
	for i, m := range req.Messages {
		if s := subs[keys[i]]; s.CanWrite {
			sends = append(sends, engine.Send{From: s, Topic: m.Topic, Private: m.Private, Event: m.Event, Data: m.Payload})
		}
	}
	if len(sends) > 0 {
		if _, err := h.rd.Engine.BroadcastMany(ctx, sends); err != nil {
			h.dbDown(c, err)
			return
		}
	}
	c.Status(http.StatusAccepted)
}

func isJSONObject(raw json.RawMessage) bool {
	return len(raw) > 0 && raw[0] == '{'
}

func (h *restBroadcast) dbDown(c *gin.Context, err error) {
	h.logger.Warn("realtime rest broadcast failed", "err", err)
	message(c, http.StatusServiceUnavailable, msgDBDown)
}

// singleParams splits "<topic>/events/<event>" from the escaped path so encoded slashes survive.
func singleParams(escapedPath string) (topic, event string, ok bool) {
	_, rest, found := strings.Cut(escapedPath, "/api/broadcast/")
	if !found {
		return "", "", false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || parts[1] != "events" {
		return "", "", false
	}
	topic, err1 := url.PathUnescape(parts[0])
	event, err2 := url.PathUnescape(parts[2])
	return topic, event, err1 == nil && err2 == nil
}

// persistTTL reads ?persist=true or ?persist[ttl]=N; 0 means do not persist.
func persistTTL(c *gin.Context) (int, error) {
	raw, hasTTL := c.GetQuery("persist[ttl]")
	if hasTTL {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return 0, engine.ErrInvalidTTL
		}
		ttl, _, err := engine.ParsePersist(json.RawMessage(`{"persist":{"ttl":` + strconv.Itoa(n) + `}}`))
		return ttl, err
	}
	switch p, _ := c.GetQuery("persist"); p {
	case "", "false":
		return 0, nil
	case "true":
		ttl, _, err := engine.ParsePersist(json.RawMessage(`{"persist":true}`))
		return ttl, err
	}
	return 0, engine.ErrInvalidTTL
}

func (h *restBroadcast) single(c *gin.Context) {
	topic, event, ok := singleParams(c.Request.URL.EscapedPath())
	if !ok {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	ctx, sess, exp, ok := h.begin(c)
	if !ok {
		return
	}
	if !validName(topic) || !validName(event) {
		invalid(c, "topic", "topic and event must be 1 to 255 bytes")
		return
	}
	ctype, _, _ := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if ctype != "application/json" && ctype != "application/octet-stream" {
		message(c, http.StatusUnsupportedMediaType, "Unsupported content type")
		return
	}
	ttl, err := persistTTL(c)
	if err != nil {
		message(c, http.StatusUnprocessableEntity, err.Error())
		return
	}
	body, ok := h.readBody(c, "payload", 1)
	if !ok {
		return
	}
	if len(body) == 0 {
		invalid(c, "payload", "can't be blank")
		return
	}
	private := c.Query("private") == "true"
	if !private && !h.rd.Engine.PublicChannelsEnabled() {
		message(c, http.StatusForbidden, msgPrivateOnly)
		return
	}
	if mp := h.rd.Engine.Limits().MaxPayload; mp > 0 && len(body) > mp {
		invalid(c, "payload", msgOversize)
		return
	}
	s := engine.Send{Topic: topic, Private: private, Event: event, TTL: ttl}
	if ctype == "application/json" {
		if !json.Valid(body) {
			invalid(c, "payload", "must be valid JSON")
			return
		}
		s.Data = body
	} else {
		s.Bin = body
	}
	if !h.reserve(c, 1) {
		return
	}
	defer h.sweep(ctx)
	key := engine.TopicKey{Topic: topic, Private: private}
	subs, err := h.senders(ctx, sess, exp, []engine.TopicKey{key})
	if err != nil {
		h.dbDown(c, err)
		return
	}
	s.From = subs[key]
	res, err := h.rd.Engine.BroadcastMany(ctx, []engine.Send{s})
	if err != nil {
		h.dbDown(c, err)
		return
	}
	writeAck(c, res[0].AckErr)
}

func writeAck(c *gin.Context, ackErr string) {
	switch ackErr {
	case "", "persistence_unauthorized":
		c.Status(http.StatusAccepted)
	case "unauthorized":
		message(c, http.StatusForbidden, msgUnauthorized)
	case "persistence_failed":
		message(c, http.StatusServiceUnavailable, msgDBDown)
	case "payload_size_exceeded":
		invalid(c, "payload", msgOversize)
	default:
		invalid(c, "payload", ackErr)
	}
}
