//go:build integration

package engine

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

func BenchmarkWriteWithDispatch(b *testing.B) {
	d := dSetup(b, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "c1", "", testPK, tbl("plain", nil))
	var lat, disp []time.Duration
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		start := time.Now()
		rows, gens := d.write(ins1("plain", i+1, userA))
		mid := time.Now()
		eng.Dispatch(context.Background(), "", rows, gens)
		disp = append(disp, time.Since(mid))
		lat = append(lat, time.Since(start))
		d.reset()
	}
	slices.Sort(lat)
	slices.Sort(disp)
	b.ReportMetric(float64(disp[len(disp)/2].Microseconds())/1000, "dispatch-p50-ms")
	b.ReportMetric(float64(lat[len(lat)/2].Microseconds())/1000, "p50-ms")
}

func BenchmarkRLSBatch1kIdentities(b *testing.B) {
	d := dSetup(b, dConfig(0))
	eng := d.eng("gw1", d.req)
	for i := range 1000 {
		u := fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1)
		d.join(eng, fmt.Sprintf("c%d", i), d.tokenFor(u), testPK, tbl("msgs", nil))
	}
	rows, gens := d.write(ins1("msgs", 1, "00000000-0000-0000-0000-000000000001"))
	eng.Dispatch(context.Background(), "", rows, gens)
	b.ResetTimer()
	for b.Loop() {
		d.reset()
		eng.Dispatch(context.Background(), "", rows, gens)
	}
}
