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

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

const (
	maxConcurrentSends = 16
	dropBudget         = 2 * time.Second
	dropDeliverBudget  = 10 * time.Second
)

type Target struct {
	realtime.Recipient
	GatewayID, URL string
	Host           string // the subscriber's host; empty means the request host
}

type routedMsg struct {
	Event     string
	Data      json.RawMessage
	BinaryB64 string
	Binary    bool
	Meta      json.RawMessage
	To        []Target
}

// router sends batches to gateways and finds who holds a recipient.
type router struct{ *core }

type sendJob struct {
	gw    gateway
	batch realtime.Batch
}

type jobKey struct{ gw, host string }

// route returns the caller gateway's share and sends every other gateway's share.
func (rt *router) route(ctx context.Context, caller string, msgs []routedMsg) []realtime.Outbound {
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
	rt.dispatch(ctx, jobs)
	return mine
}

func (rt *router) senderFor(gwID string) realtime.Sender {
	if rt.d.Local.ID != "" && gwID == rt.d.Local.ID && rt.d.LocalSender != nil {
		return rt.d.LocalSender
	}
	return rt.d.Remote
}

// dispatch sends batches concurrently, bounded; failures are counted and logged, never returned.
func (rt *router) dispatch(ctx context.Context, jobs map[jobKey]*sendJob) {
	if len(jobs) == 0 {
		return
	}
	sem := make(chan struct{}, maxConcurrentSends)
	var wg sync.WaitGroup
	skipped := 0
	for _, j := range jobs {
		acquired := false
		select {
		case sem <- struct{}{}:
			acquired = true
		case <-ctx.Done():
		}
		if err := ctx.Err(); err != nil {
			if acquired {
				<-sem
			}
			rt.d.Metrics.Inc("instancez_realtime_send_errors_total", sendErrReason(err))
			skipped++
			continue
		}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			rt.sendOne(ctx, *j)
		}()
	}
	if skipped > 0 {
		rt.d.Logger.Warn("realtime send skipped", "host", hostOf(ctx), "skipped", skipped, "reason", sendErrReason(ctx.Err()))
	}
	wg.Wait()
}

func (rt *router) sendOne(ctx context.Context, j sendJob) {
	sender := rt.senderFor(j.gw.ID)
	if sender == nil {
		rt.d.Metrics.Inc("instancez_realtime_send_errors_total", "http")
		return
	}
	ctx, span := realtime.StartSpan(ctx, "realtime.send", trace.SpanKindClient,
		attribute.String("server.address", urlHost(j.gw.URL)),
		attribute.Int("instancez.realtime.recipients", recipients(j.batch)))
	resp, err := sender.Send(ctx, j.gw.URL, j.batch)
	realtime.EndSpan(span, err)
	if err != nil {
		reason := sendErrReason(err)
		rt.d.Metrics.Inc("instancez_realtime_send_errors_total", reason)
		rt.d.Logger.Warn("realtime send failed", "host", j.batch.Host, "gateway", j.gw.ID, "reason", reason)
		return
	}
	if len(resp.Unknown) > 0 {
		rt.d.Metrics.Add("instancez_realtime_send_errors_total", int64(len(resp.Unknown)), "unknown_conn")
		rt.dropUnknown(ctx, j.batch.Host, resp.Unknown)
	}
}

func sendErrReason(err error) string {
	var se *realtime.StatusError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &se) && (se.Code == 401 || se.Code == 403):
		return "unauthorized"
	}
	return "http"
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

// dropUnknown deletes the rows of conns a gateway no longer holds, in one tx, within dropBudget.
// No caller gateway is passed so its peers on that gateway get the leave over /send.
func (rt *router) dropUnknown(ctx context.Context, host string, conns []string) {
	ctx = context.WithoutCancel(withHost(ctx, host))
	if err := rt.dropConns(ctx, conns); err != nil {
		rt.d.Logger.Warn("drop unknown conns failed", "host", host, "conns", len(conns), "err", err)
	}
}

// sendFanout tells every gateway but the caller to switch a topic's fanout mode.
func (rt *router) sendFanout(ctx context.Context, callerGW string, changes []fanoutChange) {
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
	rt.dispatch(ctx, jobs)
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

// deliver finds the live gateway of every recipient and sends each its share.
func (rt *router) deliver(ctx context.Context, outs []realtime.Outbound) {
	rt.deliverFrom(ctx, "", outs)
}

// deliverFrom is deliver for a request from callerGW, whose own share is returned; outs without recipients pass through.
func (rt *router) deliverFrom(ctx context.Context, callerGW string, outs []realtime.Outbound) []realtime.Outbound {
	var mine []realtime.Outbound
	var conns, topics []string
	for _, o := range outs {
		if len(o.To) == 0 {
			mine = append(mine, o)
		}
		for _, r := range o.To {
			conns, topics = append(conns, r.Conn), append(topics, r.Topic)
		}
	}
	if len(conns) == 0 {
		return mine
	}
	rows, err := rt.query(ctx, sqlRecipientGateways, conns, topics)
	if err != nil {
		rt.d.Logger.Warn("realtime deliver lookup failed", "host", hostOf(ctx), "err", err)
		return mine
	}
	where := make(map[[2]string]gateway, len(rows))
	for _, r := range rows {
		where[[2]string{str(r["conn_id"]), str(r["topic"])}] = gateway{ID: str(r["gateway_id"]), URL: str(r["url"]), Hosts: []string{str(r["host"])}}
	}
	msgs := make([]routedMsg, 0, len(outs))
	for _, o := range outs {
		m := routedMsg{Event: o.Event, Data: o.Data, BinaryB64: o.BinaryB64, Binary: o.Binary, Meta: o.Meta}
		for _, r := range o.To {
			if g, ok := where[[2]string{r.Conn, r.Topic}]; ok {
				m.To = append(m.To, Target{Recipient: r, GatewayID: g.ID, URL: g.URL, Host: g.Hosts[0]})
			}
		}
		if len(m.To) > 0 {
			msgs = append(msgs, m)
		}
	}
	return append(mine, rt.route(ctx, callerGW, msgs)...)
}

// dropPairsTx deletes the (conns[i], topics[i]) rows; keys are the distinct topics among them.
func (rt *router) dropPairsTx(ctx context.Context, tx domain.Tx, conns, topics []string, keys []topicKey) ([]realtime.Outbound, []fanoutChange, error) {
	prev, err := liveGateways(ctx, tx, keys)
	if err != nil {
		return nil, nil, err
	}
	deleted, err := rt.deletePairs(ctx, tx, conns, topics)
	if err != nil {
		return nil, nil, err
	}
	outs := rt.onLeave(ctx, tx, deleted)
	cur, err := liveGateways(ctx, tx, keys)
	if err != nil {
		return nil, nil, err
	}
	return outs, diffFanout(prev, cur, keys), nil
}

// dropConns deletes every row of the given conns in one topic-locked tx and tells their peers.
// The tx has dropBudget; the leaves get their own budget so a slow tx cannot cut delivery short.
func (rt *router) dropConns(ctx context.Context, conns []string) error {
	if len(conns) == 0 {
		return nil
	}
	txCtx, cancel := context.WithTimeout(ctx, dropBudget)
	defer cancel()
	rows, err := rt.query(txCtx, sqlConnsTopics, conns)
	if err != nil || len(rows) == 0 {
		return err
	}
	pc, pt := make([]string, len(rows)), make([]string, len(rows))
	seen := map[topicKey]bool{}
	var keys []topicKey
	for i, r := range rows {
		pc[i], pt[i] = str(r["conn_id"]), str(r["topic"])
		if k := (topicKey{Topic: pt[i], Private: boolean(r["private"])}); !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	var (
		outs    []realtime.Outbound
		changes []fanoutChange
	)
	err = rt.withTopicLock(txCtx, keys, func(tx domain.Tx) error {
		var err error
		outs, changes, err = rt.dropPairsTx(txCtx, tx, pc, pt, keys)
		return err
	})
	if err != nil {
		return err
	}
	sendCtx, cancelSend := context.WithTimeout(ctx, dropDeliverBudget)
	defer cancelSend()
	rt.sendFanout(sendCtx, "", changes)
	rt.deliver(sendCtx, outs)
	rt.d.Logger.Info("disconnect", "host", hostOf(ctx), "reason", "unknown_conn", "conns", len(conns), "channels", len(pc))
	return nil
}
