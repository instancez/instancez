package engine

import (
	"context"
	"fmt"
	"testing"

	"github.com/instancez/instancez/internal/domain"
)

func benchDispatch(b *testing.B, table string, n, identities int) {
	bs := make([]bnd2, n)
	for i := range bs {
		bs[i] = bnd2{conn: fmt.Sprintf("c%d", i), topic: fmt.Sprintf("realtime:t%d", i), gw: "gw1", table: table,
			user: fmt.Sprintf("00000000-0000-0000-0000-%012d", i%identities), id: 1}
	}
	f := newDfix(b, bs...)
	row := cap2(1, 'I', table, msgRow(1), "")
	ctx := WithHost(context.Background(), "h")
	gs := gens(table)
	f.e.Dispatch(ctx, []domain.Captured{row}, gs)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		f.sender.mu.Lock()
		f.sender.batches = nil
		f.sender.mu.Unlock()
		f.e.Dispatch(ctx, []domain.Captured{row}, gs)
	}
}

func BenchmarkDispatch10kSameIdentity(b *testing.B) { benchDispatch(b, "messages", 10000, 1) }

func BenchmarkDispatchFanout1000(b *testing.B) { benchDispatch(b, "plain", 1000, 1) }

func BenchmarkRLSBatch1kIdentitiesFake(b *testing.B) { benchDispatch(b, "messages", 1000, 1000) }

func BenchmarkDispatch10kColdBindings(b *testing.B) {
	bs := make([]bnd2, 10000)
	for i := range bs {
		bs[i] = bnd2{conn: fmt.Sprintf("c%d", i), topic: fmt.Sprintf("realtime:t%d", i), table: "plain", filter: "room=eq.1", id: 1}
	}
	f := newDfix(b, bs...)
	row := cap2(1, 'I', "plain", msgRow(1), "")
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		f.e.disp.mu.Lock()
		f.e.disp.bindings = nil
		f.e.disp.mu.Unlock()
		f.sender.mu.Lock()
		f.sender.batches = nil
		f.sender.mu.Unlock()
		f.e.Dispatch(WithHost(ctx, "h"), []domain.Captured{row}, gens("plain"))
	}
}
