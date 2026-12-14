package gateway

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/instancez/instancez/internal/realtime"
)

const maxSendBody = 16 << 20

var sendReadTimeout = 30 * time.Second

// Handler serves the WebSocket upgrade, /send, /metrics, /live and /ready.
func (h *Hub) Handler(master, previous string) http.Handler {
	masters := []string{master}
	if previous != "" {
		masters = append(masters, previous)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/realtime/v1/websocket", h.ServeWS)
	mux.HandleFunc("POST /send", func(w http.ResponseWriter, r *http.Request) { h.handleSend(w, r, masters) })
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		if !AnyEqual(Bearer(r), masters) {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		var sb strings.Builder
		h.metrics.WriteProm(&sb)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(sb.String()))
	})
	mux.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		if h.draining.Load() {
			http.Error(w, "draining", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	return mux
}

func (h *Hub) handleSend(w http.ResponseWriter, r *http.Request, masters []string) {
	tok := Bearer(r)
	if tok == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(sendReadTimeout))
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSendBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "request too large")
			return
		}
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	// ponytail: the raw body is buffered up to 16 MiB before auth because the host lives in it; move the host to a header to cap this.
	var head struct{ Host string }
	if err := json.Unmarshal(raw, &head); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	if !h.hostSecretMatches(tok, head.Host, masters) {
		h.log.Warn("send rejected", "host", trunc(head.Host), "reason", "unauthorized")
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var b realtime.Batch
	if err := json.Unmarshal(raw, &b); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	resp, err := h.Send(r.Context(), "", b)
	if errors.Is(err, realtime.ErrContractVersion) {
		h.log.Warn("send rejected", "host", trunc(b.Host), "reason", "contract_version")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"unsupported contract version","v":1}`))
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *Hub) hostSecretMatches(tok, host string, masters []string) bool {
	secrets := make([]string, 0, len(masters))
	for _, m := range masters {
		if s, err := realtime.DeriveHostSecret(m, host); err == nil {
			secrets = append(secrets, s)
		}
	}
	return AnyEqual(tok, secrets)
}

func Bearer(r *http.Request) string {
	v := r.Header.Get("Authorization")
	if len(v) > 7 && strings.EqualFold(v[:7], "bearer ") {
		return v[7:]
	}
	return ""
}

// AnyEqual compares in constant time and never matches an empty candidate.
func AnyEqual(tok string, candidates []string) bool {
	got := sha256.Sum256([]byte(tok))
	ok := 0
	for _, c := range candidates {
		want := sha256.Sum256([]byte(c))
		if c != "" {
			ok |= subtle.ConstantTimeCompare(got[:], want[:])
		}
	}
	return ok == 1
}
