package engine

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/instancez/instancez/internal/realtime"
)

const (
	maxConcurrentSends = 16
	dropTimeout        = 10 * time.Second
)

type Target struct {
	realtime.Recipient
	GatewayID, URL string
}

type RoutedMsg struct {
	Event     string
	Data      json.RawMessage
	BinaryB64 string
	Meta      json.RawMessage
	To        []Target
}

type sendJob struct {
	gw    gateway
	batch realtime.Batch
}

// Route returns the caller gateway's share and sends every other gateway's share.
func (e *Engine) Route(ctx context.Context, caller string, msgs []RoutedMsg) ([]realtime.Outbound, error) {
	var mine []realtime.Outbound
	jobs := map[string]*sendJob{}
	host := hostOf(ctx)
	for _, m := range msgs {
		perGW := map[string][]realtime.Recipient{}
		urls := map[string]string{}
		for _, t := range m.To {
			perGW[t.GatewayID] = append(perGW[t.GatewayID], t.Recipient)
			urls[t.GatewayID] = t.URL
		}
		for gwID, to := range perGW {
			out := realtime.Outbound{Event: m.Event, Data: m.Data, BinaryB64: m.BinaryB64, Meta: m.Meta, To: to}
			if gwID == caller {
				mine = append(mine, out)
				continue
			}
			j := jobs[gwID]
			if j == nil {
				j = &sendJob{gw: gateway{ID: gwID, URL: urls[gwID]}, batch: realtime.Batch{V: realtime.ContractVersion, Host: host}}
				jobs[gwID] = j
			}
			j.batch.Messages = append(j.batch.Messages, out)
		}
	}
	list := make([]sendJob, 0, len(jobs))
	for _, j := range jobs {
		list = append(list, *j)
	}
	e.dispatch(ctx, list)
	return mine, nil
}

func (e *Engine) senderFor(gwID string) realtime.Sender {
	if e.d.Local.ID != "" && gwID == e.d.Local.ID && e.d.LocalSender != nil {
		return e.d.LocalSender
	}
	return e.d.Remote
}

// dispatch sends batches concurrently, bounded; failures are counted and logged, never returned.
func (e *Engine) dispatch(ctx context.Context, jobs []sendJob) {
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
			e.sendOne(ctx, j)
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
	resp, err := sender.Send(ctx, j.gw.URL, j.batch)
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
	for _, conn := range resp.Unknown {
		e.d.Metrics.Inc("instancez_realtime_send_errors_total", "unknown_conn")
		go e.dropUnknown(ctx, j.gw.ID, j.batch.Host, conn)
	}
}

// dropUnknown deletes the rows of a conn the gateway no longer holds.
func (e *Engine) dropUnknown(ctx context.Context, gwID, host, conn string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(WithHost(ctx, host)), dropTimeout)
	defer cancel()
	if _, err := e.dropConn(ctx, gwID, conn, host, "unknown_conn"); err != nil {
		e.d.Logger.Warn("drop unknown conn failed", "host", host, "conn_id", conn, "err", err)
	}
}

// sendFanout tells every gateway but the caller to switch a topic's fanout mode.
func (e *Engine) sendFanout(ctx context.Context, callerGW string, changes []fanoutChange) {
	jobs := map[string]*sendJob{}
	for _, ch := range changes {
		op := realtime.ChannelOp{Op: "fanout", Topic: ch.key.Topic, Private: ch.key.Private, Fanout: ch.mode}
		for _, g := range ch.gws {
			if g.ID == callerGW {
				continue
			}
			j := jobs[g.ID]
			if j == nil {
				j = &sendJob{gw: g, batch: realtime.Batch{V: realtime.ContractVersion, Host: hostOf(ctx)}}
				jobs[g.ID] = j
			}
			j.batch.Channels = append(j.batch.Channels, op)
		}
	}
	list := make([]sendJob, 0, len(jobs))
	for _, j := range jobs {
		list = append(list, *j)
	}
	e.dispatch(ctx, list)
}

// callerFanoutOps are the fanout ops answered in the response of the calling gateway.
func callerFanoutOps(callerGW string, changes []fanoutChange) []realtime.ChannelOp {
	var ops []realtime.ChannelOp
	for _, ch := range changes {
		for _, g := range ch.gws {
			if g.ID == callerGW {
				ops = append(ops, realtime.ChannelOp{Op: "fanout", Topic: ch.key.Topic, Private: ch.key.Private, Fanout: ch.mode})
				break
			}
		}
	}
	return ops
}
