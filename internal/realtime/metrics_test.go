package realtime

import (
	"math"
	"strings"
	"sync"
	"testing"
)

func render(m *Metrics) string {
	var sb strings.Builder
	m.WriteProm(&sb)
	return sb.String()
}

func assertPanics(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Error("expected panic")
		}
	}()
	fn()
}

func TestRealtimeMetricsFormat(t *testing.T) {
	m := NewMetrics()
	m.Gauge("instancez_realtime_connections", 3)
	m.Gauge("instancez_realtime_connections", -1)
	m.Inc("instancez_realtime_disconnects_total", "idle")
	m.Add("instancez_realtime_disconnects_total", 2, "drain")
	m.Inc("instancez_realtime_messages_total", "out", "broadcast")
	m.Inc("instancez_realtime_messages_total", "in", "presence")
	m.Observe("instancez_realtime_dispatch_duration_seconds", 0.5)
	m.Observe("instancez_realtime_dispatch_duration_seconds", 1.5)
	m.Inc("instancez_realtime_changes_total", "todos", "INSERT")

	out := render(m)
	for _, want := range []string{
		"# HELP instancez_realtime_connections ",
		"# TYPE instancez_realtime_connections gauge\ninstancez_realtime_connections 2\n",
		"# TYPE instancez_realtime_disconnects_total counter\n",
		"instancez_realtime_disconnects_total{reason=\"drain\"} 2\ninstancez_realtime_disconnects_total{reason=\"idle\"} 1\n",
		"instancez_realtime_messages_total{direction=\"in\",type=\"presence\"} 1\ninstancez_realtime_messages_total{direction=\"out\",type=\"broadcast\"} 1\n",
		"# TYPE instancez_realtime_dispatch_duration_seconds summary\n",
		"instancez_realtime_dispatch_duration_seconds_sum 2\ninstancez_realtime_dispatch_duration_seconds_count 2\n",
		"instancez_realtime_changes_total{table=\"todos\",type=\"INSERT\"} 1\n",
		"instancez_realtime_gateway_leases_expired_total 0\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Count(out, "# TYPE ") != len(realtimeDefs) {
		t.Errorf("TYPE lines = %d, want %d", strings.Count(out, "# TYPE "), len(realtimeDefs))
	}
}

func TestRealtimeMetricsEmptyHasNoSeriesForLabeled(t *testing.T) {
	out := render(NewMetrics())
	if strings.Contains(out, "{") {
		t.Errorf("labeled series emitted with no observations:\n%s", out)
	}
	if !strings.Contains(out, "instancez_realtime_connections 0\n") {
		t.Error("unlabeled gauge should render 0")
	}
}

func TestRealtimeMetricsRejectsUnknownLabel(t *testing.T) {
	m := NewMetrics()
	for name, fn := range map[string]func(){
		"bad enum":      func() { m.Inc("instancez_realtime_disconnects_total", "bogus") },
		"too few":       func() { m.Inc("instancez_realtime_messages_total", "in") },
		"too many":      func() { m.Inc("instancez_realtime_connections", "x") },
		"unknown name":  func() { m.Inc("nope") },
		"empty value":   func() { m.Inc("instancez_realtime_disconnects_total", "") },
		"wrong kind":    func() { m.Gauge("instancez_realtime_disconnects_total", 1, "idle") },
		"observe count": func() { m.Observe("instancez_realtime_connections", 1) },
	} {
		t.Run(name, func(t *testing.T) { assertPanics(t, fn) })
	}
	if strings.Contains(render(m), "bogus") {
		t.Error("bad value leaked into output")
	}
}

func TestRealtimeMetricsChangesTableFree(t *testing.T) {
	m := NewMetrics()
	m.Inc("instancez_realtime_changes_total", "weird\"tbl", "too_many")
	if !strings.Contains(render(m), `table="weird\"tbl"`) {
		t.Errorf("table label not escaped:\n%s", render(m))
	}
	assertPanics(t, func() { m.Inc("instancez_realtime_changes_total", "t", "TRUNCATE") })
}

func TestRealtimeMetricsObserveEdgeValues(t *testing.T) {
	m := NewMetrics()
	m.Observe("instancez_realtime_forward_duration_seconds", 0, "ok")
	assertPanics(t, func() { m.Observe("instancez_realtime_forward_duration_seconds", -1, "ok") })
	assertPanics(t, func() { m.Observe("instancez_realtime_forward_duration_seconds", math.NaN(), "ok") })
	if !strings.Contains(render(m), "instancez_realtime_forward_duration_seconds_count{result=\"ok\"} 1\n") {
		t.Error("zero observation not counted")
	}
}

func TestRealtimeMetricsConcurrent(t *testing.T) {
	m := NewMetrics()
	var wg sync.WaitGroup
	for g := 0; g < 50; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				m.Inc("instancez_realtime_rls_checks_total", "allow")
				m.Gauge("instancez_realtime_connections", 1)
				m.Observe("instancez_realtime_dispatch_duration_seconds", 0.001)
				_ = render(m)
			}
		}()
	}
	wg.Wait()
	out := render(m)
	for _, want := range []string{
		`instancez_realtime_rls_checks_total{result="allow"} 10000`,
		"instancez_realtime_connections 10000\n",
		"instancez_realtime_dispatch_duration_seconds_count 10000\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
}
