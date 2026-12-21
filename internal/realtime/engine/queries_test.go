package engine

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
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

var registeredSQL = func() map[string]bool {
	m := make(map[string]bool, len(engineQueries))
	for _, q := range engineQueries {
		m[q] = true
	}
	return m
}()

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
}

func TestEveryDeclaredSQLConstIsRegistered(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	declared := map[string]bool{}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || (gd.Tok != token.CONST && gd.Tok != token.VAR) {
				continue
			}
			for _, sp := range gd.Specs {
				for _, id := range sp.(*ast.ValueSpec).Names {
					if strings.HasPrefix(id.Name, "sql") {
						declared[id.Name] = true
					}
				}
			}
		}
	}
	if len(declared) == 0 {
		t.Fatal("found no sql constants")
	}
	for name := range declared {
		if _, ok := engineQueries[name]; !ok {
			t.Errorf("%s is declared but missing from engineQueries", name)
		}
	}
	for name := range engineQueries {
		if !declared[name] {
			t.Errorf("%s is registered but no longer declared", name)
		}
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
