//go:build integration

package app_test

import (
	"context"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/testutil/dbboot"
)

func benchTx(b *testing.B, owner domain.OwnerDB, capture string, sql string) {
	b.Helper()
	ctx := context.Background()
	tx, err := owner.Begin(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if capture != "" {
		if _, err := tx.Exec(ctx, `SET LOCAL realtime.capture = '`+capture+`'`); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := tx.Exec(ctx, sql); err != nil {
		b.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		b.Fatal(err)
	}
}

func upd(tbl string) string { return `UPDATE ` + tbl + ` SET n = n + 1` }

func BenchmarkCapture(b *testing.B) {
	owner, _ := dbboot.StartContainer(b)
	ctx := context.Background()
	cfg := rtConfig()
	cfg.Tables = capTables(true)
	cfg.Tables["plain"] = capTables(false)["items"]
	cfg.Tables["quiet"] = capTables(true)["items"]
	if err := app.NewMigrator(owner).Apply(ctx, cfg); err != nil {
		b.Fatal(err)
	}
	for _, tbl := range []string{"items", "plain", "quiet"} {
		if _, err := owner.Exec(ctx, `INSERT INTO `+tbl+` (body, n) SELECT 'x', i FROM generate_series(1, 10000) i`); err != nil {
			b.Fatal(err)
		}
	}
	subscribe := func(b *testing.B) {
		b.Helper()
		if _, err := owner.Exec(ctx, `INSERT INTO realtime.subscriptions (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role)
			VALUES ('c1','realtime:t',false,'1','g','b','2.0.0','anon') ON CONFLICT DO NOTHING`); err != nil {
			b.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `INSERT INTO realtime.bindings (conn_id, topic, ord, id, event, schema_name, table_name)
			VALUES ('c1','realtime:t',0,1,'*','public','items') ON CONFLICT DO NOTHING`); err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _, _ = owner.Exec(ctx, `DELETE FROM realtime.subscriptions`) })
	}

	b.Run("UpdateBulkOverhead", func(b *testing.B) {
		subscribe(b)
		variants := []struct {
			name, capture, table string
			total                time.Duration
		}{
			{name: "base", table: "plain"},
			{name: "outside", table: "quiet"},
			{name: "nosubs", capture: "on", table: "quiet"},
			{name: "overcap", capture: "on", table: "items"},
		}
		for i := 0; i < b.N; i++ {
			if i%10 == 0 {
				for _, tbl := range []string{"plain", "quiet", "items"} {
					if err := owner.ExecDDL(ctx, `VACUUM `+tbl); err != nil {
						b.Fatal(err)
					}
				}
			}
			for j := range variants {
				v := &variants[(i+j)%len(variants)]
				start := time.Now()
				benchTx(b, owner, v.capture, upd(v.table))
				v.total += time.Since(start)
			}
		}
		base := float64(variants[0].total)
		for _, v := range variants {
			b.ReportMetric(float64(v.total)/float64(b.N)/1e6, v.name+"_ms")
		}
		b.ReportMetric((float64(variants[1].total)/base-1)*100, "outside_pct")
		b.ReportMetric((float64(variants[2].total)/base-1)*100, "nosubs_pct")
		b.ReportMetric(float64(variants[3].total)/base, "overcap_x")
	})
	b.Run("NoSubscribersInsert", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			benchTx(b, owner, "on", `INSERT INTO items (body) VALUES ('x')`)
		}
	})
	b.Run("NoTriggerInsert", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			benchTx(b, owner, "", `INSERT INTO plain (body) VALUES ('x')`)
		}
	})
	b.Run("Subscribed", func(b *testing.B) {
		subscribe(b)
		b.Run("InsertBulk1000", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				benchTx(b, owner, "on", `INSERT INTO items (body) SELECT 'x' FROM generate_series(1, 1000)`)
			}
		})
		b.Run("InsertBulk1000NoTrigger", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				benchTx(b, owner, "", `INSERT INTO plain (body) SELECT 'x' FROM generate_series(1, 1000)`)
			}
		})
	})

	b.Run("TempVsUnlogged", func(b *testing.B) {
		for _, tc := range []struct{ name, create, clear string }{
			{"temp", `CREATE TEMP TABLE IF NOT EXISTS bench_buf (seq bigint GENERATED ALWAYS AS IDENTITY, kind "char", new jsonb) ON COMMIT DELETE ROWS`, ``},
			{"unlogged", `CREATE UNLOGGED TABLE IF NOT EXISTS public.bench_buf_u (seq bigint GENERATED ALWAYS AS IDENTITY, txid bigint DEFAULT txid_current(), kind "char", new jsonb)`, `DELETE FROM public.bench_buf_u WHERE txid = txid_current()`},
		} {
			b.Run(tc.name, func(b *testing.B) {
				buf := "bench_buf"
				if tc.name == "unlogged" {
					buf = "public.bench_buf_u"
					if _, err := owner.Exec(ctx, tc.create); err != nil {
						b.Fatal(err)
					}
				}
				for i := 0; i < b.N; i++ {
					tx, err := owner.Begin(ctx)
					if err != nil {
						b.Fatal(err)
					}
					if tc.name == "temp" {
						if _, err := tx.Exec(ctx, tc.create); err != nil {
							b.Fatal(err)
						}
					}
					if _, err := tx.Exec(ctx, `INSERT INTO `+buf+` (kind, new) SELECT 'I', jsonb_build_object('id', g, 'body', 'x') FROM generate_series(1, 1000) g`); err != nil {
						b.Fatal(err)
					}
					if _, err := tx.Query(ctx, `SELECT seq, kind::text, new FROM `+buf+` ORDER BY seq`); err != nil {
						b.Fatal(err)
					}
					if tc.clear != "" {
						if _, err := tx.Exec(ctx, tc.clear); err != nil {
							b.Fatal(err)
						}
					}
					if err := tx.Commit(ctx); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	})
}
