package gateway

import (
	"bufio"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const corkFlushAt = 64 << 10

var corkBufs = sync.Pool{New: func() any { b := make([]byte, 0, corkFlushAt); return &b }}

// corkConn holds writes while corked so a batch of frames leaves in one syscall.
type corkConn struct {
	net.Conn
	mu      sync.Mutex
	corked  bool
	buf     *[]byte
	closeAt atomic.Int64
}

func (cc *corkConn) Write(p []byte) (int, error) {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	if !cc.corked || cc.buf == nil || (len(*cc.buf) == 0 && len(p) >= corkFlushAt) {
		return cc.send(p)
	}
	*cc.buf = append(*cc.buf, p...)
	if len(*cc.buf) >= corkFlushAt {
		if err := cc.flushLocked(); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (cc *corkConn) cork() {
	cc.mu.Lock()
	cc.corked = true
	if cc.buf == nil {
		cc.buf = corkBufs.Get().(*[]byte)
	}
	cc.mu.Unlock()
}

func (cc *corkConn) uncork() error {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	cc.corked = false
	err := cc.flushLocked()
	if cc.buf != nil && cap(*cc.buf) <= 2*corkFlushAt {
		corkBufs.Put(cc.buf)
	}
	cc.buf = nil
	return err
}

func (cc *corkConn) flushLocked() error {
	if cc.buf == nil || len(*cc.buf) == 0 {
		return nil
	}
	_, err := cc.send(*cc.buf)
	*cc.buf = (*cc.buf)[:0]
	return err
}

// Close sends corked bytes first, such as the library's close echo, all within one closeGrace.
func (cc *corkConn) Close() error {
	cc.closeAt.CompareAndSwap(0, time.Now().Add(closeGrace).UnixNano())
	_ = cc.SetWriteDeadline(time.Unix(0, cc.closeAt.Load()))
	cc.mu.Lock()
	cc.corked = false
	if cc.buf != nil && len(*cc.buf) > 0 {
		_, _ = cc.Conn.Write(*cc.buf)
		*cc.buf = (*cc.buf)[:0]
	}
	cc.mu.Unlock()
	return cc.Conn.Close()
}

func (cc *corkConn) send(p []byte) (int, error) {
	_ = cc.SetWriteDeadline(time.Now().Add(writeTimeout))
	if at := cc.closeAt.Load(); at != 0 {
		_ = cc.SetWriteDeadline(time.Unix(0, at))
	}
	return cc.Conn.Write(p)
}

// corkWriter hands websocket.Accept a corkConn in place of the hijacked socket.
type corkWriter struct {
	http.ResponseWriter
	cc *corkConn
}

func (w *corkWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	if err := brw.Flush(); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	w.cc = &corkConn{Conn: conn}
	return w.cc, bufio.NewReadWriter(brw.Reader, bufio.NewWriterSize(w.cc, brw.Writer.Size())), nil
}

// WriteHeaderNow keeps gin's early header flush, which websocket.Accept looks for.
func (w *corkWriter) WriteHeaderNow() {
	if g, ok := w.ResponseWriter.(interface{ WriteHeaderNow() }); ok {
		g.WriteHeaderNow()
	}
}
