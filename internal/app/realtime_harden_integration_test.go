//go:build integration

package app_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
)

func TestHarden_RealtimeSteadyStateTakesNoTableLock(t *testing.T) {
	db := startPostgres(t)
	ctx := context.Background()
	m := app.NewMigrator(db).LockTimeout(time.Second)
	if err := m.Apply(ctx, &domain.Config{Version: 1, Auth: &domain.Auth{}, Realtime: &domain.Realtime{}}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, s := range []string{
		`SELECT realtime._ensure_partition()`,
		`INSERT INTO realtime.messages (topic, extension, payload, event, private) VALUES ('t', 'broadcast', '{}', 'e', false)`,
		`INSERT INTO realtime.subscriptions (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role) VALUES ('c', 't', false, '1', 'g', 'b', '2', 'anon')`,
		`INSERT INTO realtime.bindings (conn_id, topic, ord, id, event, schema_name, table_name) VALUES ('c', 't', 0, 1, '*', 'public', 'x')`,
		`INSERT INTO realtime.presence (conn_id, topic, private, key, phx_ref, meta) VALUES ('c', 't', false, 'k', 'r', '{}')`,
	} {
		if _, err := tx.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- m.Harden(ctx, nil) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("steady-state Harden must not wait on a row lock: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Harden blocked behind a row lock on the realtime tables")
	}
}

func TestHarden_ForeignRealtimeMessagesLayoutFailsClearly(t *testing.T) {
	db := startPostgres(t)
	ctx := context.Background()
	for _, s := range []string{
		`CREATE SCHEMA realtime`,
		`CREATE TABLE realtime.messages (topic text NOT NULL, extension text NOT NULL, payload jsonb, event text, private boolean DEFAULT false,
  updated_at timestamp NOT NULL DEFAULT now(), inserted_at timestamp NOT NULL DEFAULT now(), id uuid NOT NULL DEFAULT gen_random_uuid(),
  PRIMARY KEY (id, inserted_at)) PARTITION BY RANGE (inserted_at)`,
	} {
		if _, err := db.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	err := app.NewMigrator(db).Harden(ctx, nil)
	if err == nil {
		t.Fatal("a foreign realtime.messages layout must fail Harden")
	}
	for _, want := range []string{"realtime.messages", "skip_broadcast", "DROP SCHEMA realtime"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error must mention %q: %v", want, err)
		}
	}
}
