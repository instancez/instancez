package gateway

import (
	"bufio"
	"net"
	"net/http"
	"sync"
	"time"
)

const corkFlushAt = 64 << 10

// corkConn holds writes while corked so a batch of frames leaves in one syscall.
type corkConn struct {
	net.Conn
	mu     sync.Mutex
	corked bool
	buf    []byte
}

func (cc *corkConn) Write(p []byte) (int, error) {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	if !cc.corked {
		return cc.send(p)
	}
	cc.buf = append(cc.buf, p...)
	if len(cc.buf) >= corkFlushAt {
		if err := cc.flushLocked(); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (cc *corkConn) cork(sizeHint int) {
	if cc == nil {
		return
	}
	cc.mu.Lock()
	cc.corked = true
	cc.buf = make([]byte, 0, min(sizeHint, corkFlushAt))
	cc.mu.Unlock()
}

func (cc *corkConn) uncork() error {
	if cc == nil {
		return nil
	}
	cc.mu.Lock()
	defer cc.mu.Unlock()
	cc.corked = false
	err := cc.flushLocked()
	cc.buf = nil
	return err
}

func (cc *corkConn) flushLocked() error {
	if len(cc.buf) == 0 {
		return nil
	}
	_, err := cc.send(cc.buf)
	cc.buf = cc.buf[:0]
	return err
}

func (cc *corkConn) send(p []byte) (int, error) {
	_ = cc.SetWriteDeadline(time.Now().Add(writeTimeout))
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
