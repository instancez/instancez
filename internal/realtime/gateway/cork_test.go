package gateway

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type fakeNetConn struct {
	net.Conn
	writes    [][]byte
	deadlines []time.Time
	err       error
	closed    bool
}

func (f *fakeNetConn) Write(p []byte) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	f.writes = append(f.writes, append([]byte(nil), p...))
	return len(p), nil
}

func (f *fakeNetConn) Close() error {
	f.closed = true
	return nil
}

func (f *fakeNetConn) SetWriteDeadline(t time.Time) error {
	f.deadlines = append(f.deadlines, t)
	return nil
}

func TestCorkConnSendsBatchInOneWrite(t *testing.T) {
	f := &fakeNetConn{}
	cc := &corkConn{Conn: f}
	cc.cork()
	for _, s := range []string{"a", "bb", "ccc"} {
		if n, err := cc.Write([]byte(s)); err != nil || n != len(s) {
			t.Fatalf("Write(%q) = %d, %v", s, n, err)
		}
	}
	if len(f.writes) != 0 {
		t.Fatalf("corked writes reached the socket: %q", f.writes)
	}
	if err := cc.uncork(); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 1 || string(f.writes[0]) != "abbccc" {
		t.Fatalf("writes = %q, want one write of abbccc", f.writes)
	}
	if cc.buf != nil {
		t.Fatal("buffer kept after uncork")
	}
}

func TestCorkConnPassesThroughWhenUncorked(t *testing.T) {
	f := &fakeNetConn{}
	cc := &corkConn{Conn: f}
	_, _ = cc.Write([]byte("x"))
	_, _ = cc.Write([]byte("y"))
	if len(f.writes) != 2 {
		t.Fatalf("writes = %q, want two direct writes", f.writes)
	}
	if err := cc.uncork(); err != nil || len(f.writes) != 2 {
		t.Fatalf("empty uncork wrote or failed: %q, %v", f.writes, err)
	}
}

func TestCorkConnFlushesAtLimit(t *testing.T) {
	f := &fakeNetConn{}
	cc := &corkConn{Conn: f}
	cc.cork()
	big := bytes.Repeat([]byte("z"), corkFlushAt)
	if _, err := cc.Write(big); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 1 || len(f.writes[0]) != corkFlushAt {
		t.Fatalf("got %d writes, want the full buffer flushed once", len(f.writes))
	}
	_, _ = cc.Write([]byte("tail"))
	if err := cc.uncork(); err != nil || len(f.writes) != 2 || string(f.writes[1]) != "tail" {
		t.Fatalf("tail not sent after the limit flush: %d writes, %v", len(f.writes), err)
	}
}

func TestCorkConnSetsDeadlinePerSend(t *testing.T) {
	f := &fakeNetConn{}
	cc := &corkConn{Conn: f}
	before := time.Now()
	_, _ = cc.Write([]byte("x"))
	if len(f.deadlines) != 1 || f.deadlines[0].Before(before.Add(writeTimeout)) {
		t.Fatalf("deadlines = %v, want one at least writeTimeout ahead", f.deadlines)
	}
}

func TestCorkConnReportsSendError(t *testing.T) {
	boom := errors.New("boom")
	f := &fakeNetConn{}
	cc := &corkConn{Conn: f}
	cc.cork()
	_, _ = cc.Write([]byte("x"))
	f.err = boom
	if err := cc.uncork(); !errors.Is(err, boom) {
		t.Fatalf("uncork err = %v, want boom", err)
	}
	if _, err := cc.Write([]byte("y")); !errors.Is(err, boom) {
		t.Fatalf("Write after uncork err = %v, want a direct send", err)
	}
}

type countConn struct {
	net.Conn
	mu     sync.Mutex
	writes int
}

func (c *countConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.writes++
	c.mu.Unlock()
	return c.Conn.Write(p)
}

// corkPair returns a server Conn behind a corkWriter, with frames queued but its writeLoop not started.
func corkPair(t *testing.T, frames int) (*Conn, *websocket.Conn, context.Context) {
	t.Helper()
	ready := make(chan *Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cw := &corkWriter{ResponseWriter: w}
		ws, err := websocket.Accept(cw, r, nil)
		if err != nil {
			t.Error(err)
			close(ready)
			return
		}
		c := &Conn{ws: ws, cc: cw.cc, outWake: make(chan struct{}, 1), log: slog.New(slog.DiscardHandler)}
		c.ctx, c.cancel = context.WithCancel(context.Background())
		for i := range frames {
			c.outQ = append(c.outQ, outItem{data: []byte(strconv.Itoa(i)), typ: websocket.MessageText})
		}
		ready <- c
		<-c.ctx.Done()
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	client, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.CloseNow() })
	c := <-ready
	if c == nil {
		t.FailNow()
	}
	t.Cleanup(func() {
		c.cancel()
		_ = c.ws.CloseNow()
	})
	return c, client, ctx
}

func readFrames(t *testing.T, ctx context.Context, client *websocket.Conn, n int) {
	t.Helper()
	for i := range n {
		_, data, err := client.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != strconv.Itoa(i) {
			t.Fatalf("frame %d = %q, want in-order delivery", i, data)
		}
	}
}

func TestWriteLoopSendsQueuedBatchInOneWrite(t *testing.T) {
	const frames = 50
	c, client, ctx := corkPair(t, frames)
	counter := &countConn{Conn: c.cc.Conn}
	c.cc.Conn = counter
	c.wg.Add(1)
	go c.writeLoop()
	c.wakeWriter()
	readFrames(t, ctx, client, frames)
	counter.mu.Lock()
	defer counter.mu.Unlock()
	if counter.writes != 1 {
		t.Fatalf("socket writes = %d, want the %d-frame batch in one write", counter.writes, frames)
	}
}

func TestWriteLoopFlushesBatchBeforeQueuedClose(t *testing.T) {
	c, client, ctx := corkPair(t, 3)
	c.outQ = append(c.outQ, outItem{closing: true, closeCode: websocket.StatusPolicyViolation, closeText: "slow consumer"})
	c.wg.Add(1)
	go c.writeLoop()
	c.wakeWriter()
	readFrames(t, ctx, client, 3)
	if _, _, err := client.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("read err = %v, want close 1008 after the batch", err)
	}
}

func TestWriteLoopFlushesCloseWrittenWhileCorked(t *testing.T) {
	c, client, ctx := corkPair(t, 1)
	c.cc.cork()
	go func() { _ = c.ws.Close(websocket.StatusPolicyViolation, "slow consumer") }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		c.cc.mu.Lock()
		n := len(*c.cc.buf)
		c.cc.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("close frame never reached the corked buffer")
		}
	}
	c.wg.Add(1)
	go c.writeLoop()
	c.wakeWriter()
	if _, _, err := client.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("read err = %v, want the corked close 1008 flushed", err)
	}
}

func TestCorkConnCloseSendsCorkedBytes(t *testing.T) {
	f := &fakeNetConn{}
	cc := &corkConn{Conn: f}
	cc.cork()
	_, _ = cc.Write([]byte("echo"))
	if err := cc.Close(); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 1 || string(f.writes[0]) != "echo" || !f.closed {
		t.Fatalf("writes = %q closed = %v, want echo sent then close", f.writes, f.closed)
	}
}

func TestCorkConnCloseBoundsAStuckSend(t *testing.T) {
	server, client := net.Pipe()
	defer func() { _ = client.Close() }()
	cc := &corkConn{Conn: server}
	sent := make(chan error, 1)
	go func() {
		_, err := cc.Write([]byte("nobody reads this"))
		sent <- err
	}()
	for deadline := time.Now().Add(5 * time.Second); cc.mu.TryLock(); time.Sleep(time.Millisecond) {
		cc.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("send never started")
		}
	}
	start := time.Now()
	_ = cc.Close()
	if took := time.Since(start); took > closeGrace+2*time.Second {
		t.Fatalf("Close took %v behind a stuck send, want about closeGrace", took)
	}
	if err := <-sent; err == nil {
		t.Fatal("stuck send succeeded after Close")
	}
}

func TestPeerCloseDuringCorkedBatchIsClean(t *testing.T) {
	c, client, ctx := corkPair(t, 0)
	c.cc.cork()
	go func() {
		for {
			if _, _, err := c.ws.Read(ctx); err != nil {
				return
			}
		}
	}()
	if err := client.Close(websocket.StatusNormalClosure, "bye"); err != nil {
		t.Fatalf("client close = %v, want the echo the server corked", err)
	}
}

func TestCorkConnCloseBoundsQueuedSendsTogether(t *testing.T) {
	server, client := net.Pipe()
	defer func() { _ = client.Close() }()
	cc := &corkConn{Conn: server}
	const senders = 8
	sent := make(chan error, senders)
	for range senders {
		go func() {
			_, err := cc.Write([]byte("nobody reads this"))
			sent <- err
		}()
	}
	for deadline := time.Now().Add(5 * time.Second); cc.mu.TryLock(); time.Sleep(time.Millisecond) {
		cc.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("send never started")
		}
	}
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	_ = cc.Close()
	if took := time.Since(start); took > 2*closeGrace {
		t.Fatalf("Close took %v behind %d queued sends, want one closeGrace in total", took, senders)
	}
	for range senders {
		if err := <-sent; err == nil {
			t.Fatal("send succeeded after Close")
		}
	}
}

func TestCorkConnWriteAfterCloseFails(t *testing.T) {
	server, client := net.Pipe()
	defer func() { _ = client.Close() }()
	cc := &corkConn{Conn: server}
	cc.cork()
	_ = cc.Close()
	if _, err := cc.Write([]byte("late")); err == nil {
		t.Fatal("corked write after Close succeeded, want an error")
	}
	_ = cc.uncork()
}
