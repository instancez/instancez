package app

import (
	"crypto/md5"
	"fmt"
	"slices"
	"strings"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime/schema"
)

func realtimePolicyName(op string, i int) string {
	return fmt.Sprintf("realtime_messages_%s_%d", op, i)
}

// generateRealtimePolicies enables RLS on realtime.messages and recreates every configured policy.
func generateRealtimePolicies(rt *domain.Realtime) []string {
	ddl := []string{`ALTER TABLE realtime.messages ENABLE ROW LEVEL SECURITY;`}
	if rt == nil {
		return ddl
	}
	for i, p := range rt.Policies {
		kind := "PERMISSIVE"
		if p.Type == "restrictive" {
			kind = "RESTRICTIVE"
		}
		exts := "broadcast,presence"
		if len(p.Extensions) > 0 {
			exts = strings.Join(p.Extensions, ",")
		}
		ext := fmt.Sprintf("extension = ANY ('{%s}')", exts)
		for _, op := range p.Operations {
			var clause string
			switch op {
			case "select":
				clause = fmt.Sprintf("USING (%s AND (%s))", ext, p.Using)
			case "insert":
				clause = fmt.Sprintf("WITH CHECK (%s AND (%s))", ext, p.WithCheck)
			default:
				continue
			}
			name := realtimePolicyName(op, i)
			ddl = append(ddl,
				fmt.Sprintf("DROP POLICY IF EXISTS %s ON realtime.messages;", name),
				fmt.Sprintf("CREATE POLICY %s ON realtime.messages AS %s FOR %s %s;", name, kind, strings.ToUpper(op), clause))
		}
	}
	return ddl
}

func realtimePolicyNames(c *domain.Config) []string {
	if c == nil || c.Realtime == nil {
		return nil
	}
	var names []string
	for i, p := range c.Realtime.Policies {
		for _, op := range p.Operations {
			names = append(names, realtimePolicyName(op, i))
		}
	}
	return names
}

// diffRemovedRealtimePolicies drops policies the new config no longer generates.
func diffRemovedRealtimePolicies(old, new *domain.Config) []string {
	kept := realtimePolicyNames(new)
	var ddl []string
	for _, name := range realtimePolicyNames(old) {
		if !slices.Contains(kept, name) {
			ddl = append(ddl, fmt.Sprintf("DROP POLICY IF EXISTS %s ON realtime.messages;", name))
		}
	}
	return ddl
}

var realtimeTriggerNames = []string{"inz_rt_ins", "inz_rt_upd_pre", "inz_rt_upd", "inz_rt_del"}

// realtimeCacheKey must match the md5 expression in realtime._subscribed.
func realtimeCacheKey(schema, table string) string {
	quote := func(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
	return fmt.Sprintf("%x", md5.Sum([]byte(quote(schema)+"."+quote(table))))
}

// generateRealtimeTriggers emits the capture triggers for a realtime table.
func generateRealtimeTriggers(name string, t domain.Table) []string {
	if !t.RealtimeEnabled() {
		return nil
	}
	tbl := qualifiedTableName(name, t)
	cacheKey := "realtime.t_" + realtimeCacheKey(t.EffectiveSchema(), name)
	markerKey := "realtime.m_" + realtimeCacheKey(t.EffectiveSchema(), name)
	return []string{
		fmt.Sprintf("CREATE OR REPLACE TRIGGER inz_rt_ins AFTER INSERT ON %s\n  REFERENCING NEW TABLE AS inz_new FOR EACH STATEMENT\n  WHEN (%s)\n  EXECUTE FUNCTION realtime.capture();", tbl, schema.CaptureOn),
		fmt.Sprintf("CREATE OR REPLACE TRIGGER inz_rt_upd_pre BEFORE UPDATE ON %s\n  FOR EACH STATEMENT\n  WHEN (%s)\n  EXECUTE FUNCTION realtime.capture_prime();", tbl, schema.CaptureOn),
		fmt.Sprintf("CREATE OR REPLACE TRIGGER inz_rt_upd AFTER UPDATE ON %[1]s\n  FOR EACH ROW\n  WHEN (%[2]s AND current_setting('%[3]s', true) IS DISTINCT FROM 'n')\n  EXECUTE FUNCTION realtime.capture_update('%[3]s', '%[4]s');", tbl, schema.CaptureOn, cacheKey, markerKey),
		fmt.Sprintf("CREATE OR REPLACE TRIGGER inz_rt_del AFTER DELETE ON %s\n  REFERENCING OLD TABLE AS inz_old FOR EACH STATEMENT\n  WHEN (%s)\n  EXECUTE FUNCTION realtime.capture();", tbl, schema.CaptureOn),
	}
}

// diffRemovedRealtimeTriggers drops capture triggers on tables that stay but stop being realtime.
func diffRemovedRealtimeTriggers(old, new *domain.Config) []string {
	var ddl []string
	for _, name := range sortedKeys(old.Tables) {
		oldTable := old.Tables[name]
		newTable, kept := new.Tables[name]
		if !oldTable.RealtimeEnabled() || !kept || newTable.RealtimeEnabled() {
			continue
		}
		for _, trg := range realtimeTriggerNames {
			ddl = append(ddl, fmt.Sprintf("DROP TRIGGER IF EXISTS %s ON %s;", trg, qualifiedTableName(name, oldTable)))
		}
	}
	return ddl
}
