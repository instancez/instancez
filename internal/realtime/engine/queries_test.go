package engine

import (
	"context"
	"slices"
	"testing"

	"github.com/instancez/instancez/internal/domain"
)

var engineQueries = map[string]string{
	"sqlJoin": sqlJoin, "sqlMaintain": sqlMaintain, "sqlConnTopics": sqlConnTopics, "sqlConnsTopics": sqlConnsTopics, "sqlGetSub": sqlGetSub,
	"sqlUpdateIdentity": sqlUpdateIdentity, "sqlUpsertGateway": sqlUpsertGateway, "sqlExpireGateways": sqlExpireGateways,
	"sqlDeadRows": sqlDeadRows, "sqlUnreportedRows": sqlUnreportedRows,
	"sqlMissingRows": sqlMissingRows, "sqlGatewayTopics": sqlGatewayTopics, "sqlDeleteBindings": sqlDeleteBindings,
	"sqlBumpGens": sqlBumpGens, "sqlBumpChannelGens": sqlBumpChannelGens, "sqlDeletePresence": sqlDeletePresence,
	"sqlDeleteSubs": sqlDeleteSubs, "sqlRecipientGateways": sqlRecipientGateways, "sqlLiveGateways": sqlLiveGateways,
	"sqlAuthorize": sqlAuthorize, "sqlLockTopics": sqlLockTopics, "sqlReplay": sqlReplay,
	"sqlDispatchBindings": sqlDispatchBindings, "sqlDeleteConnPresence": sqlDeleteConnPresence,
	"sqlPresence": sqlPresence, "sqlPresenceLeaveRecipients": sqlPresenceLeaveRecipients,
	"sqlEnsurePartition": sqlEnsurePartition, "sqlInsertMessage": sqlInsertMessage, "sqlRecipients": sqlRecipients,
}

func queryName(sql string) (string, bool) {
	for name, q := range engineQueries {
		if q == sql {
			return name, true
		}
	}
	return "", false
}

func TestEngineQueriesAreDistinct(t *testing.T) {
	seen := map[string]string{}
	for name, q := range engineQueries {
		if q == "" {
			t.Errorf("%s is empty", name)
		}
		if prev, dup := seen[q]; dup {
			t.Errorf("%s and %s share the same SQL", prev, name)
		}
		seen[q] = name
	}
	if len(engineQueries) != 29 {
		t.Errorf("registry has %d queries, want 29", len(engineQueries))
	}
}

func TestFakeRecordsUnregisteredSQL(t *testing.T) {
	db := &fakeDB{}
	tx := &fakeTx{f: db}
	ctx := context.Background()
	if _, err := tx.Query(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Query(ctx, sqlMaintain); err != nil {
		t.Fatal(err)
	}
	if want := []string{"SELECT 1"}; !slices.Equal(db.unknownSQL, want) {
		t.Fatalf("unknownSQL = %q, want %q", db.unknownSQL, want)
	}
}

func TestFakeInjectedBeginAndRLSErrors(t *testing.T) {
	db := &fakeDB{beginErr: context.Canceled, rlsErr: context.DeadlineExceeded}
	if _, err := db.WithRLS(context.Background(), domain.Session{}); err != context.DeadlineExceeded {
		t.Fatalf("WithRLS err = %v", err)
	}
	if _, err := db.Begin(context.Background()); err != context.Canceled {
		t.Fatalf("Begin err = %v", err)
	}
}
