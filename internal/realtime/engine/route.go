package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/instancez/instancez/internal/realtime"
)

const (
	maxConcurrentSends = 16
	dropTimeout        = 10 * time.Second
)

type Target struct {
	realtime.Recipient
	GatewayID, URL string
	Host           string // the subscriber's host; empty means the request host
}

type RoutedMsg struct {
	Event     string
	Data      json.RawMessage
	BinaryB64 string
	Binary    bool
	Meta      json.RawMessage
	To        []Target
}

type sendJob struct {
	gw    gateway
	batch realtime.Batch
}

type jobKey struct{ gw, host string }

// Route returns the caller gateway's share and sends every other gateway's share.
func (e *Engine) Route(ctx context.Context, caller string, msgs []RoutedMsg) ([]realtime.Outbound, error) {
	var mine []realtime.Outbound
	jobs := map[jobKey]*sendJob{}
	reqHost := hostOf(ctx)
	for _, m := range msgs {
		perDest := map[jobKey][]realtime.Recipient{}
		urls := map[string]string{}
		for _, t := range m.To {
			k := jobKey{t.GatewayID, cmp.Or(t.Host, reqHost)}
			perDest[k] = append(perDest[k], t.Recipient)
			urls[t.GatewayID] = t.URL
		}
		for k, to := range perDest {
			out := realtime.Outbound{Event: m.Event, Data: m.Data, BinaryB64: m.BinaryB64, Binary: m.Binary, Meta: m.Meta, To: to}
			if k.gw == caller && k.host == reqHost {
				mine = append(mine, out)
				continue
			}
			j := jobs[k]
			if j == nil {
				j = &sendJob{gw: gateway{ID: k.gw, URL: urls[k.gw]}, batch: realtime.Batch{V: realtime.ContractVersion, Host: k.host}}
				jobs[k] = j
			}
			j.batch.Messages = append(j.batch.Messages, out)
		}
	}
	e.dispatch(ctx, jobs)
	return mine, nil
}

func (e *Engine) senderFor(gwID string) realtime.Sender {
	if e.d.Local.ID != "" && gwID == e.d.Local.ID && e.d.LocalSender != nil {
		return e.d.LocalSender
	}
	return e.d.Remote
}

// dispatch sends batches concurrently, bounded; failures are counted and logged, never returned.
func (e *Engine) dispatch(ctx context.Context, jobs map[jobKey]*sendJob) {
	if len(jobs) == 0 {
		return
	}
	sem := make(chan struct{}, maxConcurrentSends)
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			e.sendOne(ctx, *j)
		}()
	}
	wg.Wait()
}

func (e *Engine) sendOne(ctx context.Context, j sendJob) {
	sender := e.senderFor(j.gw.ID)
	if sender == nil {
		e.d.Metrics.Inc("instancez_realtime_send_errors_total", "http")
		return
	}
	ctx, span := realtime.StartSpan(ctx, "realtime.send", trace.SpanKindClient,
		attribute.String("server.address", urlHost(j.gw.URL)),
		attribute.Int("instancez.realtime.recipients", recipients(j.batch)))
	resp, err := sender.Send(ctx, j.gw.URL, j.batch)
	realtime.EndSpan(span, err)
	if err != nil {
		reason := "http"
		var se *realtime.StatusError
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			reason = "timeout"
		case errors.As(err, &se) && (se.Code == 401 || se.Code == 403):
			reason = "unauthorized"
		}
		e.d.Metrics.Inc("instancez_realtime_send_errors_total", reason)
		e.d.Logger.Warn("realtime send failed", "host", j.batch.Host, "gateway", j.gw.ID, "reason", reason)
		return
	}
	if len(resp.Unknown) > 0 {
		e.d.Metrics.Add("instancez_realtime_send_errors_total", int64(len(resp.Unknown)), "unknown_conn")
		go e.dropUnknown(ctx, j.gw.ID, j.batch.Host, resp.Unknown)
	}
}

func urlHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

func recipients(b realtime.Batch) int {
	n := 0
	for _, m := range b.Messages {
		n += len(m.To)
	}
	return n
}

// dropUnknown deletes the rows of conns a gateway no longer holds, one goroutine per gateway.
// No caller gateway is passed so its peers on that gateway get the leave over /send.
func (e *Engine) dropUnknown(ctx context.Context, gwID, host string, conns []string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(WithHost(ctx, host)), dropTimeout)
	defer cancel()
	for _, conn := range conns {
		if _, err := e.dropConn(ctx, "", conn, host, "unknown_conn"); err != nil {
			e.d.Logger.Warn("drop unknown conn failed", "host", host, "conn_id", conn, "err", err)
		}
	}
}

// sendFanout tells every gateway but the caller to switch a topic's fanout mode.
func (e *Engine) sendFanout(ctx context.Context, callerGW string, changes []fanoutChange) {
	jobs := map[jobKey]*sendJob{}
	reqHost := hostOf(ctx)
	for _, ch := range changes {
		op := realtime.ChannelOp{Op: "fanout", Topic: ch.key.Topic, Private: ch.key.Private, Fanout: ch.mode}
		for _, g := range ch.gws {
			for _, host := range cmpHosts(g.Hosts, reqHost) {
				if g.ID == callerGW && host == reqHost {
					continue
				}
				k := jobKey{g.ID, host}
				j := jobs[k]
				if j == nil {
					j = &sendJob{gw: g, batch: realtime.Batch{V: realtime.ContractVersion, Host: host}}
					jobs[k] = j
				}
				j.batch.Channels = append(j.batch.Channels, op)
			}
		}
	}
	e.dispatch(ctx, jobs)
}

// callerFanoutOps are the fanout ops answered in the response of the calling gateway.
func callerFanoutOps(callerGW string, changes []fanoutChange) []realtime.ChannelOp {
	var ops []realtime.ChannelOp
	for _, ch := range changes {
		if slices.ContainsFunc(ch.gws, func(g gateway) bool { return g.ID == callerGW }) {
			ops = append(ops, realtime.ChannelOp{Op: "fanout", Topic: ch.key.Topic, Private: ch.key.Private, Fanout: ch.mode})
		}
	}
	return ops
}

// cmpHosts lists the gateway's hosts, or the request host when none are recorded.
func cmpHosts(hosts []string, reqHost string) []string {
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, cmp.Or(h, reqHost))
	}
	return slices.Compact(out)
}
