package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func okResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func dialTo(addr string) *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, n, addr)
	}}}
}

func secretOf(host string) string { return "s:" + host }

func TestForwardHostSetsHostHeader(t *testing.T) {
	var gotHost, gotAuth, gotPath, gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotAuth, gotPath, gotCT = r.Host, r.Header.Get("Authorization"), r.URL.Path, r.Header.Get("Content-Type")
		_, _ = w.Write([]byte(`{"v":1,"future_field":true,"reject":{"status":401,"error":"nope"}}`))
	}))
	defer srv.Close()
	u := &HTTPUpstream{Base: srv.URL + "/", ForwardHost: true, Secret: secretOf}
	res, err := u.Event(context.Background(), Event{V: 1, Host: "Proj.Example.com:443", Kind: "connect"})
	if err != nil {
		t.Fatal(err)
	}
	if gotHost != "proj.example.com" || gotAuth != "Bearer s:proj.example.com" || gotPath != "/realtime/v1/_events" || gotCT != "application/json" {
		t.Errorf("host=%q auth=%q path=%q ct=%q", gotHost, gotAuth, gotPath, gotCT)
	}
	if res.Reject == nil || res.Reject.Status != 401 {
		t.Errorf("unknown fields must be ignored and known ones decoded: %+v", res)
	}
}

func TestNoForwardHostKeepsUpstreamHost(t *testing.T) {
	var gotHost string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		_, _ = w.Write([]byte(`{"v":1}`))
	}))
	defer srv.Close()
	u := &HTTPUpstream{Base: srv.URL, Secret: secretOf}
	if _, err := u.Event(context.Background(), Event{Host: "proj.example.com"}); err != nil {
		t.Fatal(err)
	}
	if gotHost == "proj.example.com" || gotHost == "" {
		t.Errorf("Host header = %q, want the upstream's own", gotHost)
	}
}

func TestUpstreamTemplateSubstitutesValidatedHost(t *testing.T) {
	var gotHost, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotPath = r.Host, r.URL.Path
		_, _ = w.Write([]byte(`{"v":1,"lease_ms":60000}`))
	}))
	defer srv.Close()
	u := &HTTPUpstream{Base: "http://{host}/base", Secret: secretOf, Client: dialTo(srv.Listener.Addr().String())}
	resp, err := u.Lease(context.Background(), LeaseReq{V: 1, Host: "Proj.Example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if gotHost != "proj.example.com" || gotPath != "/base/realtime/v1/_lease" || resp.LeaseMS != 60000 {
		t.Errorf("host=%q path=%q resp=%+v", gotHost, gotPath, resp)
	}
}

func TestHostTemplateRejectsBadHost(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"v":1}`))
	}))
	defer srv.Close()
	u := &HTTPUpstream{Base: "http://{host}", Secret: secretOf, Client: dialTo(srv.Listener.Addr().String())}
	for _, h := range []string{"", "127.0.0.1", "[::1]", "a/b.com", "a@b.com", "evil.com#x", "a b.com", "a.com?x=1", "a.com:0", "0x7f.1", "exämple.com", strings.Repeat("a", 64) + ".com", "a.com\r\nX: y"} {
		if _, err := u.Event(context.Background(), Event{Host: h}); err == nil {
			t.Errorf("Event(%q): want error", h)
		}
		if _, err := u.Lease(context.Background(), LeaseReq{Host: h}); err == nil {
			t.Errorf("Lease(%q): want error", h)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("bad hosts reached the upstream %d times", hits.Load())
	}
}

func TestUpstreamNoRedirects(t *testing.T) {
	var landed atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		landed.Add(1)
		_, _ = w.Write([]byte(`{"v":1}`))
	}))
	defer target.Close()
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/x", http.StatusTemporaryRedirect)
	}))
	defer front.Close()
	for name, c := range map[string]*http.Client{"nil client": nil, "custom client": {Timeout: time.Minute}} {
		u := &HTTPUpstream{Base: front.URL, Secret: secretOf, Client: c}
		if _, err := u.Event(context.Background(), Event{Host: "a.example.com"}); err == nil {
			t.Errorf("%s: want error on 307", name)
		}
	}
	if landed.Load() != 0 {
		t.Fatal("redirect was followed")
	}
}

func TestForwardTimeoutDefault30s(t *testing.T) {
	var deadline time.Time
	rt := rtFunc(func(r *http.Request) (*http.Response, error) {
		deadline, _ = r.Context().Deadline()
		return okResponse(`{"v":1}`), nil
	})
	u := &HTTPUpstream{Base: "http://x.example.com", Secret: secretOf, Client: &http.Client{Transport: rt}}
	if _, err := u.Event(context.Background(), Event{Host: "a.example.com"}); err != nil {
		t.Fatal(err)
	}
	if d := time.Until(deadline); d < 29*time.Second || d > 30*time.Second {
		t.Errorf("default deadline in %v, want about 30s", d)
	}
	u.Timeout = 2 * time.Second
	if _, err := u.Event(context.Background(), Event{Host: "a.example.com"}); err != nil {
		t.Fatal(err)
	}
	if d := time.Until(deadline); d < time.Second || d > 2*time.Second {
		t.Errorf("custom deadline in %v, want about 2s", d)
	}
}

func TestUpstreamTimeoutFires(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	u := &HTTPUpstream{Base: srv.URL, Secret: secretOf, Timeout: 50 * time.Millisecond}
	start := time.Now()
	_, err := u.Event(context.Background(), Event{Host: "a.example.com"})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) >= 10*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

func TestUpstreamErrors(t *testing.T) {
	cases := map[string]func(http.ResponseWriter){
		"500": func(w http.ResponseWriter) { w.WriteHeader(500) },
		"400 contract": func(w http.ResponseWriter) {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"unsupported contract version","v":1}`))
		},
		"404":            func(w http.ResponseWriter) { w.WriteHeader(404) },
		"bad json":       func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{`)) },
		"empty 200 body": func(w http.ResponseWriter) {},
	}
	for name, h := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h(w) }))
		u := &HTTPUpstream{Base: srv.URL, Secret: secretOf}
		if _, err := u.Event(context.Background(), Event{Host: "a.example.com"}); err == nil {
			t.Errorf("%s: want error", name)
		}
		if _, err := u.Lease(context.Background(), LeaseReq{Host: "a.example.com"}); err == nil {
			t.Errorf("%s lease: want error", name)
		}
		srv.Close()
	}
}

func TestUpstreamNoSecretNoRequest(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	for _, sec := range []func(string) string{nil, func(string) string { return "" }} {
		u := &HTTPUpstream{Base: srv.URL, Secret: sec}
		if _, err := u.Event(context.Background(), Event{Host: "a.example.com"}); err == nil {
			t.Error("want error without a secret")
		}
	}
	if hits.Load() != 0 {
		t.Error("request sent without a secret")
	}
}

func TestUpstreamPropagatesTraceparent(t *testing.T) {
	prev := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	defer otel.SetTextMapPropagator(prev)
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("traceparent")
		_, _ = w.Write([]byte(`{"v":1}`))
	}))
	defer srv.Close()
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, TraceFlags: trace.FlagsSampled,
	})
	u := &HTTPUpstream{Base: srv.URL, Secret: secretOf}
	if _, err := u.Event(trace.ContextWithSpanContext(context.Background(), sc), Event{Host: "a.example.com"}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "00-01000000000000000000000000000000-0200000000000000-01") {
		t.Errorf("traceparent = %q", got)
	}
	got = "unset"
	if _, err := u.Event(context.Background(), Event{Host: "a.example.com"}); err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Errorf("no span, traceparent = %q", got)
	}
}

func TestHTTPSenderPostsURLVerbatim(t *testing.T) {
	var gotURI, gotAuth string
	var gotBatch Batch
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURI, gotAuth = r.RequestURI, r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBatch)
		_, _ = w.Write([]byte(`{"v":1,"unknown":["c1"],"extra":1}`))
	}))
	defer srv.Close()
	s := &HTTPSender{Secret: "tok"}
	for _, path := range []string{"/send", "/realtime/v1/_send", "/send/?a=b"} {
		resp, err := s.Send(context.Background(), srv.URL+path, Batch{V: 1, Host: "a.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if gotURI != path || gotAuth != "Bearer tok" || gotBatch.Host != "a.example.com" || len(resp.Unknown) != 1 {
			t.Errorf("%s: uri=%q auth=%q batch=%+v resp=%+v", path, gotURI, gotAuth, gotBatch, resp)
		}
	}
}

func TestHTTPSenderErrorsDoNotRetry(t *testing.T) {
	for _, status := range []int{401, 404, 500} {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(status)
		}))
		if _, err := (&HTTPSender{Secret: "t"}).Send(context.Background(), srv.URL+"/send", Batch{V: 1}); err == nil {
			t.Errorf("%d: want error", status)
		}
		if hits.Load() != 1 {
			t.Errorf("%d: %d attempts, want 1", status, hits.Load())
		}
		srv.Close()
	}
}

func TestHTTPSenderRejectsContractMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"v":2}`)) }))
	defer srv.Close()
	if _, err := (&HTTPSender{}).Send(context.Background(), srv.URL, Batch{V: 1}); !errors.Is(err, ErrContractVersion) {
		t.Fatalf("err = %v", err)
	}
}

func TestHTTPSenderTimeout5s(t *testing.T) {
	var deadline time.Time
	rt := rtFunc(func(r *http.Request) (*http.Response, error) {
		deadline, _ = r.Context().Deadline()
		return okResponse(`{"v":1}`), nil
	})
	s := &HTTPSender{Client: &http.Client{Transport: rt}}
	if _, err := s.Send(context.Background(), "http://x.example.com/send", Batch{V: 1}); err != nil {
		t.Fatal(err)
	}
	if d := time.Until(deadline); d < 4*time.Second || d > 5*time.Second {
		t.Errorf("deadline in %v, want about 5s", d)
	}
}

func TestRegressionSendRetryOnlyBeforeWrite(t *testing.T) {
	refused := &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
	t.Run("refused before write retries once", func(t *testing.T) {
		var n atomic.Int32
		rt := rtFunc(func(r *http.Request) (*http.Response, error) {
			if n.Add(1) == 1 {
				return nil, refused
			}
			return okResponse(`{"v":1}`), nil
		})
		if _, err := (&HTTPSender{Client: &http.Client{Transport: rt}}).Send(context.Background(), "http://x.example.com/send", Batch{V: 1}); err != nil || n.Load() != 2 {
			t.Fatalf("err=%v attempts=%d", err, n.Load())
		}
	})
	t.Run("refused twice gives up after one retry", func(t *testing.T) {
		var n atomic.Int32
		rt := rtFunc(func(r *http.Request) (*http.Response, error) { n.Add(1); return nil, refused })
		if _, err := (&HTTPSender{Client: &http.Client{Transport: rt}}).Send(context.Background(), "http://x.example.com/send", Batch{V: 1}); err == nil || n.Load() != 2 {
			t.Fatalf("err=%v attempts=%d", err, n.Load())
		}
	})
	t.Run("reset after headers written never retries", func(t *testing.T) {
		var n atomic.Int32
		rt := rtFunc(func(r *http.Request) (*http.Response, error) {
			n.Add(1)
			httptrace.ContextClientTrace(r.Context()).WroteHeaders()
			return nil, &net.OpError{Op: "read", Err: syscall.ECONNRESET}
		})
		if _, err := (&HTTPSender{Client: &http.Client{Transport: rt}}).Send(context.Background(), "http://x.example.com/send", Batch{V: 1}); err == nil || n.Load() != 1 {
			t.Fatalf("err=%v attempts=%d", err, n.Load())
		}
	})
	t.Run("timeout never retries", func(t *testing.T) {
		var n atomic.Int32
		rt := rtFunc(func(r *http.Request) (*http.Response, error) { n.Add(1); return nil, context.DeadlineExceeded })
		if _, err := (&HTTPSender{Client: &http.Client{Transport: rt}}).Send(context.Background(), "http://x.example.com/send", Batch{V: 1}); err == nil || n.Load() != 1 {
			t.Fatalf("err=%v attempts=%d", err, n.Load())
		}
	})
	t.Run("server closes after reading request", func(t *testing.T) {
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			c, _, _ := w.(http.Hijacker).Hijack()
			_ = c.Close()
		}))
		defer srv.Close()
		if _, err := (&HTTPSender{}).Send(context.Background(), srv.URL+"/send", Batch{V: 1}); err == nil || n.Load() != 1 {
			t.Fatalf("err=%v attempts=%d", err, n.Load())
		}
	})
	t.Run("real refused port dials twice", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()
		var dials atomic.Int32
		c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, n, a string) (net.Conn, error) {
			dials.Add(1)
			return (&net.Dialer{}).DialContext(ctx, n, a)
		}}}
		if _, err := (&HTTPSender{Client: c}).Send(context.Background(), "http://"+addr+"/send", Batch{V: 1}); err == nil || dials.Load() != 2 {
			t.Fatalf("err=%v dials=%d", err, dials.Load())
		}
	})
}

func TestHTTPSenderNoRedirects(t *testing.T) {
	var landed atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { landed.Add(1) }))
	defer target.Close()
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer front.Close()
	if _, err := (&HTTPSender{}).Send(context.Background(), front.URL, Batch{V: 1}); err == nil || landed.Load() != 0 {
		t.Fatalf("err=%v landed=%d", err, landed.Load())
	}
}

func TestNon2xxIsTypedStatusError(t *testing.T) {
	for _, code := range []int{400, 401, 404, 503} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }))
		var se *StatusError
		_, err := (&HTTPUpstream{Base: srv.URL, Secret: secretOf}).Event(context.Background(), Event{Host: "a.example.com"})
		if !errors.As(err, &se) || se.Code != code {
			t.Errorf("Event %d: %v", code, err)
		}
		_, err = (&HTTPUpstream{Base: srv.URL, Secret: secretOf}).Lease(context.Background(), LeaseReq{Host: "a.example.com"})
		if !errors.As(err, &se) || se.Code != code {
			t.Errorf("Lease %d: %v", code, err)
		}
		_, err = (&HTTPSender{Secret: "t"}).Send(context.Background(), srv.URL+"/send", Batch{V: 1})
		if !errors.As(err, &se) || se.Code != code {
			t.Errorf("Send %d: %v", code, err)
		}
		srv.Close()
	}
	var se *StatusError
	if _, err := (&HTTPUpstream{Base: "http://x", Secret: secretOf}).Event(context.Background(), Event{Host: "127.0.0.1"}); errors.As(err, &se) {
		t.Error("a local validation error must not be a StatusError")
	}
}
