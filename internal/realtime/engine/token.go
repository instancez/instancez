package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

func (e *sessions) accessToken(ctx context.Context, ev realtime.Event, sub *subRow) (realtime.Result, error) {
	c := chanOf(ev)
	ok := realtime.Result{Messages: []realtime.Outbound{reply(c, "ok", map[string]any{})}}
	var p struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(ev.Frame.Payload, &p)
	if p.AccessToken == "" {
		return ok, nil
	}
	id, err := e.identify(ctx, ev.APIKey, p.AccessToken)
	var af *authFailure
	if errors.As(err, &af) {
		return e.closeChannel(ctx, ev, sub.Sub, systemMsg(c, "error", refreshReason(af.reason)))
	}
	if err != nil {
		return realtime.Result{}, err
	}
	if sub.Session.Role == id.session.Role && claimsJSON(sub.Claims) == claimsJSON(id.claims) {
		return ok, nil
	}

	next := sub.Sub
	next.Session, next.Claims = id.session, id.claims
	caps := publicCaps
	if sub.Private {
		if caps, err = e.authorizeChannel(ctx, next, sub.PresenceEnabled); err != nil {
			return realtime.Result{}, err
		}
		if !caps.canJoin() {
			msg := "You no longer have permission to read from this Channel topic: " + sub.SubTopic
			return e.closeChannel(ctx, ev, sub.Sub, systemMsg(c, "error", msg))
		}
	}

	key := TopicKey{sub.Topic, sub.Private}
	var (
		gws     map[TopicKey][]gateway
		updated bool
		leaves  []realtime.Outbound
	)
	err = e.withTopicLock(ctx, []TopicKey{key}, func(tx domain.Tx) error {
		n, err := tx.Exec(ctx, sqlUpdateIdentity, sub.Conn, sub.Topic, id.session.Role, id.session.UserID, id.session.Email,
			claimsJSON(id.claims), id.exp, caps.Read, caps.Write, caps.Persist, caps.PresenceRead, caps.PresenceWrite, sub.JoinRef)
		if err != nil {
			return err
		}
		updated = n > 0
		if updated {
			if _, err := tx.Exec(ctx, sqlBumpChannelGens, sub.Conn, sub.Topic); err != nil {
				return err
			}
		}
		if updated && !caps.PresenceWrite {
			if leaves, err = e.dropPresenceTx(ctx, tx, sub.Sub); err != nil {
				return err
			}
		}
		var lerr error
		gws, lerr = liveGateways(ctx, tx, []TopicKey{key})
		return lerr
	})
	if err != nil {
		return realtime.Result{}, err
	}
	if !updated {
		return unmatchedTopic(ev), nil
	}
	grant := &realtime.Grant{
		Private: sub.Private, Read: caps.Read, Write: caps.Write, Presence: sub.PresenceEnabled,
		Self: sub.Self, Ack: sub.Ack, Exp: id.exp, Vsn: sub.Vsn, Fanout: fanoutMode(len(gws[key])), Limits: e.limits(),
	}
	ok.Messages = append(ok.Messages, e.r.deliverFrom(ctx, ev.Gateway.ID, leaves)...)
	ok.Channels = []realtime.ChannelOp{{Op: "set", Conn: sub.Conn, Topic: sub.Topic, JoinRef: sub.JoinRef, Grant: grant}}
	return ok, nil
}

func refreshReason(reason string) string {
	if strings.HasPrefix(reason, "InvalidJWTToken: Token has expired") {
		return strings.TrimPrefix(reason, "InvalidJWTToken: ")
	}
	return reason
}

// closeChannel pushes a system error, drops the subscription and closes the channel.
func (e *sessions) closeChannel(ctx context.Context, ev realtime.Event, sub Sub, system realtime.Outbound) (realtime.Result, error) {
	res, err := e.dropSub(ctx, ev, sub)
	if err != nil {
		return realtime.Result{}, err
	}
	c := chanOf(ev)
	res.Messages = append([]realtime.Outbound{system, closeMsg(c)}, res.Messages...)
	return res, nil
}
