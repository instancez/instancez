package realtime

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"testing"
)

type metricKind int

const (
	counter metricKind = iota
	gauge
	summary
)

func (k metricKind) String() string { return [...]string{"counter", "gauge", "summary"}[k] }

type metricDef struct {
	name   string
	help   string
	kind   metricKind
	labels []string
	// enums[i] is the allowed set for labels[i]; nil means free-form.
	enums [][]string
}

var (
	directions   = []string{"in", "out"}
	messageTypes = []string{"broadcast", "presence", "postgres_changes", "system", "control"}
)

var realtimeDefs = []metricDef{
	{"instancez_realtime_broadcasts_total", "Broadcasts by path", counter, []string{"path"}, [][]string{{"fast", "serve", "rest", "db"}}},
	{"instancez_realtime_bytes_total", "Realtime bytes", counter, []string{"direction"}, [][]string{directions}},
	{"instancez_realtime_changes_total", "Postgres changes seen", counter, []string{"table", "type"}, [][]string{nil, {"INSERT", "UPDATE", "DELETE", "too_many"}}},
	{"instancez_realtime_channels", "Joined channels", gauge, []string{"type"}, [][]string{{"public", "private"}}},
	{"instancez_realtime_connections", "Open realtime connections", gauge, nil, nil},
	{"instancez_realtime_disconnects_total", "Realtime disconnects", counter, []string{"reason"}, [][]string{{"client_close", "heartbeat_timeout", "idle", "limit", "server_close", "drain", "error"}}},
	{"instancez_realtime_dispatch_dropped_total", "Change dispatches dropped because the queue stayed full", counter, nil, nil},
	{"instancez_realtime_dispatch_queued", "Change dispatches waiting for a worker", gauge, nil, nil},
	{"instancez_realtime_dispatch_duration_seconds", "Change dispatch duration", summary, nil, nil},
	{"instancez_realtime_drain_errors_total", "Capture drains that failed after the write committed", counter, nil, nil},
	{"instancez_realtime_forward_duration_seconds", "Gateway forward duration", summary, []string{"result"}, [][]string{{"ok", "error", "timeout"}}},
	{"instancez_realtime_gateway_leases_expired_total", "Expired gateway leases", counter, nil, nil},
	{"instancez_realtime_joins_total", "Channel joins", counter, []string{"result"}, [][]string{{"ok", "unauthorized", "invalid", "limit", "error"}}},
	{"instancez_realtime_messages_dropped_total", "Dropped messages", counter, []string{"reason"}, [][]string{{"malformed", "binary_on_v1", "queue_full", "foreign_conn", "unknown_host"}}},
	{"instancez_realtime_messages_total", "Realtime messages", counter, []string{"direction", "type"}, [][]string{directions, messageTypes}},
	{"instancez_realtime_rate_limited_total", "Rate limited events", counter, []string{"kind"}, [][]string{{"messages", "presence", "connections", "channels", "payload", "queue"}}},
	{"instancez_realtime_rls_checks_total", "Realtime RLS checks", counter, []string{"result"}, [][]string{{"allow", "deny", "error"}}},
	{"instancez_realtime_send_errors_total", "Serve send errors", counter, []string{"reason"}, [][]string{{"unknown_conn", "timeout", "http", "unauthorized"}}},
}

type series struct {
	labels []string
	value  int64
	sum    float64
	count  int64
}

// Metrics holds realtime series; label values are validated against fixed enums.
type Metrics struct {
	mu     sync.Mutex
	defs   map[string]*metricDef
	series map[string]map[string]*series
}

var Default = NewMetrics()

func NewMetrics() *Metrics {
	m := &Metrics{defs: map[string]*metricDef{}, series: map[string]map[string]*series{}}
	for i := range realtimeDefs {
		d := &realtimeDefs[i]
		m.defs[d.name] = d
		m.series[d.name] = map[string]*series{}
	}
	return m
}

func (m *Metrics) Inc(name string, labels ...string) { m.Add(name, 1, labels...) }

func (m *Metrics) Add(name string, n int64, labels ...string) {
	if n < 0 {
		m.bad("negative add to %s", name)
		return
	}
	m.update(name, counter, labels, func(s *series) { s.value += n })
}

func (m *Metrics) Gauge(name string, delta int64, labels ...string) {
	m.update(name, gauge, labels, func(s *series) { s.value += delta })
}

func (m *Metrics) Observe(name string, seconds float64, labels ...string) {
	if seconds < 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		m.bad("invalid observation %v for %s", seconds, name)
		return
	}
	m.update(name, summary, labels, func(s *series) { s.sum += seconds; s.count++ })
}

func (m *Metrics) update(name string, kind metricKind, labels []string, apply func(*series)) {
	d := m.defs[name]
	if d == nil || d.kind != kind {
		m.bad("unknown %s metric %q", kind, name)
		return
	}
	if err := d.validate(labels); err != nil {
		m.bad("%s: %v", name, err)
		return
	}
	key := strings.Join(labels, "\x00")
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.series[name][key]
	if s == nil {
		s = &series{labels: append([]string(nil), labels...)}
		m.series[name][key] = s
	}
	apply(s)
}

func (d *metricDef) validate(values []string) error {
	if len(values) != len(d.labels) {
		return fmt.Errorf("want %d label values, got %d", len(d.labels), len(values))
	}
	for i, v := range values {
		if v == "" {
			return fmt.Errorf("empty value for label %s", d.labels[i])
		}
		if enum := d.enums[i]; enum != nil && !contains(enum, v) {
			return fmt.Errorf("label %s: unknown value %q", d.labels[i], v)
		}
	}
	return nil
}

func contains(set []string, v string) bool {
	for _, s := range set {
		if s == v {
			return true
		}
	}
	return false
}

// bad panics under go test and drops the sample in production.
func (m *Metrics) bad(format string, args ...any) {
	if testing.Testing() {
		panic("realtime metrics: " + fmt.Sprintf(format, args...))
	}
}

func (d *metricDef) labelString(values []string) string {
	if len(values) == 0 {
		return ""
	}
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = fmt.Sprintf("%s=%q", d.labels[i], v)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// WriteProm appends the realtime series in Prometheus text format.
func (m *Metrics) WriteProm(sb *strings.Builder) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range realtimeDefs {
		d := &realtimeDefs[i]
		fmt.Fprintf(sb, "\n# HELP %s %s\n# TYPE %s %s\n", d.name, d.help, d.name, d.kind)
		rows := m.series[d.name]
		if len(rows) == 0 && len(d.labels) == 0 {
			rows = map[string]*series{"": {}}
		}
		keys := make([]string, 0, len(rows))
		for k := range rows {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			s := rows[k]
			ls := d.labelString(s.labels)
			if d.kind == summary {
				fmt.Fprintf(sb, "%s_sum%s %g\n%s_count%s %d\n", d.name, ls, s.sum, d.name, ls, s.count)
				continue
			}
			fmt.Fprintf(sb, "%s%s %d\n", d.name, ls, s.value)
		}
	}
}
