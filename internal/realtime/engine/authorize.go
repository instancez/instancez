package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

// authorizeTopic runs realtime.authorize as the session's own role and rolls the probes back.
func (s *sessions) authorizeTopic(ctx context.Context, sub Sub, read, write []string) (readOK, writeOK []bool, err error) {
	if read == nil {
		read = []string{}
	}
	if write == nil {
		write = []string{}
	}
	ctx, span := realtime.StartSpan(ctx, "realtime.authorize", trace.SpanKindInternal,
		attribute.Bool("instancez.realtime.private", sub.Private))
	defer func() {
		span.SetAttributes(attribute.Bool("instancez.realtime.read", slices.Contains(readOK, true)),
			attribute.Bool("instancez.realtime.write", slices.Contains(writeOK, true)))
		realtime.EndSpan(span, err)
	}()
	err = s.withTx(ctx, sub.Session, func(tx domain.Tx) error {
		row, qerr := tx.QueryRow(ctx, sqlAuthorize, sub.SubTopic, read, write)
		if qerr != nil {
			return qerr
		}
		if row == nil {
			return fmt.Errorf("realtime.authorize returned no row")
		}
		if readOK, qerr = boolList(row["read_ok"], len(read)); qerr != nil {
			return qerr
		}
		writeOK, qerr = boolList(row["write_ok"], len(write))
		if qerr != nil {
			return qerr
		}
		// Probe rows must never commit.
		return errProbeRollback
	})
	if errors.Is(err, errProbeRollback) {
		err = nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, ok := range slices.Concat(readOK, writeOK) {
		if ok {
			s.d.Metrics.Inc("instancez_realtime_rls_checks_total", "allow")
		} else {
			s.d.Metrics.Inc("instancez_realtime_rls_checks_total", "deny")
		}
	}
	return readOK, writeOK, nil
}

var errProbeRollback = fmt.Errorf("probe rollback")

func boolList(v any, want int) ([]bool, error) {
	if v == nil && want == 0 {
		return nil, nil
	}
	items, ok := v.([]any)
	if !ok || len(items) != want {
		return nil, fmt.Errorf("realtime.authorize: want %d booleans, got %v", want, v)
	}
	out := make([]bool, want)
	for i, it := range items {
		out[i], _ = it.(bool)
	}
	return out, nil
}

// channelCaps is the outcome of authorizing one private channel.
type channelCaps struct{ Read, Write, Persist, PresenceRead, PresenceWrite bool }

func (c channelCaps) canJoin() bool { return c.Read || c.PresenceRead }

// authorizeChannel probes broadcast read, presence read when enabled, and the three write extensions.
func (s *sessions) authorizeChannel(ctx context.Context, sub Sub, presenceEnabled bool) (channelCaps, error) {
	read := []string{"broadcast"}
	if presenceEnabled {
		read = append(read, "presence")
	}
	r, w, err := s.authorizeTopic(ctx, sub, read, []string{"broadcast", "presence", "persistence"})
	if err != nil {
		return channelCaps{}, err
	}
	c := channelCaps{Read: r[0], Write: w[0], PresenceWrite: w[1], Persist: w[2]}
	if presenceEnabled {
		c.PresenceRead = r[1]
	}
	return c, nil
}

var publicCaps = channelCaps{Read: true, Write: true, PresenceRead: true, PresenceWrite: true}
