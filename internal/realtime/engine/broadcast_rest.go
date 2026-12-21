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

func (s *sessions) broadcastREST(ctx context.Context, host string, sess domain.Session, exp *time.Time, msgs []RESTSend) ([]SendResult, error) {
	ctx = withHost(ctx, host)
	subs := make(map[topicKey]*Sub, len(msgs))
	sends := make([]send, len(msgs))
	for i, m := range msgs {
		k := topicKey{Topic: m.Topic, Private: m.Private}
		sub, ok := subs[k]
		if !ok {
			sub = &Sub{
				Topic: topicPrefix + m.Topic, SubTopic: m.Topic, Private: m.Private, Self: true,
				Session: sess, TokenExp: exp, CanWrite: true,
			}
			if m.Private {
				_, w, err := s.authorizeTopic(ctx, *sub, nil, []string{"broadcast", "persistence"})
				if err != nil {
					return nil, err
				}
				sub.CanWrite, sub.CanPersist = w[0], w[1]
			}
			subs[k] = sub
		}
		sends[i] = send{From: sub, RESTSend: m}
	}
	return s.disp.broadcastMany(ctx, sends)
}

// ErrUnauthorized is a missing, invalid or expired REST credential.
var ErrUnauthorized = errors.New("unauthorized")

// authenticateREST: a bearer overrides the apikey and never falls back to anon.
func (s *sessions) authenticateREST(ctx context.Context, apikey, bearer string) (domain.Session, *time.Time, error) {
	id, err := s.identify(ctx, apikey, bearer)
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
