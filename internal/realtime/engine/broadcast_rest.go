package engine

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/instancez/instancez/internal/domain"
)

// RESTSend is one REST broadcast message.
type RESTSend struct {
	Topic   string // without the realtime: prefix
	Private bool
	Event   string
	Data    json.RawMessage
	Bin     []byte
	TTL     int
}

// BroadcastREST authorizes each distinct (Topic, Private) once as sess, then sends in order.
func (e *sessions) BroadcastREST(ctx context.Context, host string, sess domain.Session, exp *time.Time, msgs []RESTSend) ([]SendResult, error) {
	ctx = withHost(ctx, host)
	subs := make(map[TopicKey]*Sub, len(msgs))
	sends := make([]send, len(msgs))
	for i, m := range msgs {
		k := TopicKey{Topic: m.Topic, Private: m.Private}
		s, ok := subs[k]
		if !ok {
			s = &Sub{
				Topic: topicPrefix + m.Topic, SubTopic: m.Topic, Private: m.Private, Self: true,
				Session: sess, TokenExp: exp, CanWrite: true,
			}
			if m.Private {
				_, w, err := e.authorizeTopic(ctx, *s, nil, []string{"broadcast", "persistence"})
				if err != nil {
					return nil, err
				}
				s.CanWrite, s.CanPersist = w[0], w[1]
			}
			subs[k] = s
		}
		sends[i] = send{From: s, Topic: m.Topic, Private: m.Private, Event: m.Event, Data: m.Data, Bin: m.Bin, TTL: m.TTL}
	}
	return e.disp.broadcastMany(ctx, sends)
}

// ErrUnauthorized is a missing, invalid or expired REST credential.
var ErrUnauthorized = errors.New("unauthorized")

// AuthenticateREST resolves an apikey and optional bearer; a bearer overrides the apikey and never falls back to anon.
func (e *sessions) AuthenticateREST(ctx context.Context, apikey, bearer string) (domain.Session, *time.Time, error) {
	id, err := e.identify(ctx, apikey, bearer)
	var af *authFailure
	if errors.As(err, &af) {
		return domain.Session{}, nil, ErrUnauthorized
	}
	if err != nil {
		return domain.Session{}, nil, err
	}
	var exp *time.Time
	if id.exp > 0 {
		t := time.Unix(id.exp, 0)
		exp = &t
	}
	return id.session, exp, nil
}
