package realtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

const (
	defaultForwardTimeout = 30 * time.Second
	sendTimeout           = 5 * time.Second
	maxResponseBytes      = 32 << 20
)

// StatusError is a non-2xx answer from the peer.
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("upstream status %d", e.Code) }

var errNoSecret = errors.New("no secret for host")

// HTTPUpstream forwards gateway events to serve over HTTP.
type HTTPUpstream struct {
	Base        string // may contain a {host} placeholder
	ForwardHost bool
	Timeout     time.Duration
	Secret      func(host string) string
	Client      *http.Client
}

func (u *HTTPUpstream) Event(ctx context.Context, ev Event) (Result, error) {
	var res Result
	err := u.call(ctx, ev.Host, "/realtime/v1/_events", ev, &res)
	return res, err
}

func (u *HTTPUpstream) Lease(ctx context.Context, req LeaseReq) (LeaseResp, error) {
	var res LeaseResp
	err := u.call(ctx, req.Host, "/realtime/v1/_lease", req, &res)
	return res, err
}

func (u *HTTPUpstream) call(ctx context.Context, rawHost, path string, in, out any) error {
	host, err := NormalizeHost(rawHost)
	if err != nil {
		return err
	}
	var secret string
	if u.Secret != nil {
		secret = u.Secret(host)
	}
	if secret == "" {
		return errNoSecret
	}
	hostHeader := ""
	if u.ForwardHost {
		hostHeader = host
	}
	timeout := u.Timeout
	if timeout <= 0 {
		timeout = defaultForwardTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	url := strings.TrimRight(strings.ReplaceAll(u.Base, "{host}", host), "/") + path
	return postJSON(ctx, u.Client, url, hostHeader, secret, in, out)
}

// HTTPSender posts batches to a gateway's /send endpoint.
type HTTPSender struct {
	Secret string
	Client *http.Client
}

// Send retries once, only when the connection failed before any request byte was written.
func (s *HTTPSender) Send(ctx context.Context, url string, b Batch) (SendResp, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	var out SendResp
	for attempt := 0; ; attempt++ {
		var wrote atomic.Bool
		tctx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { wrote.Store(true) }})
		err := postJSON(tctx, s.Client, url, "", s.Secret, b, &out)
		if err == nil {
			return out, CheckVersion(out.V)
		}
		retryable := errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET)
		if attempt > 0 || wrote.Load() || !retryable {
			return SendResp{}, err
		}
	}
}

func postJSON(ctx context.Context, c *http.Client, url, hostHeader, secret string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secret)
	if hostHeader != "" {
		req.Host = hostHeader
	}
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(req.Header))
	resp, err := noRedirects(c).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return &StatusError{Code: resp.StatusCode}
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(out)
}

func noRedirects(c *http.Client) *http.Client {
	var cp http.Client
	if c != nil {
		cp = *c
	}
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cp
}
