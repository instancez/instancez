package vet

import (
	"fmt"
	"maps"
	"slices"

	"github.com/instancez/instancez/internal/domain"
)

func ruleRealtime(c *ctx) {
	for _, name := range slices.Sorted(maps.Keys(c.cfg.Tables)) {
		t := c.cfg.Tables[name]
		if !t.RealtimeEnabled() {
			continue
		}
		at := []any{"tables", name, "realtime"}
		label := tableLabel(name, t)
		if !slices.ContainsFunc(t.Fields, func(f domain.Field) bool { return f.PrimaryKey }) {
			c.add("realtime-no-pk", Medium, at, "Realtime table has no primary key",
				fmt.Sprintf("Change events for %s carry `Error 400: Bad Request, no primary key` and cannot be RLS-checked.", label),
				"Add a primary key field.")
		}
		switch {
		case !t.EffectiveRLSEnabled():
			c.add("realtime-rls-disabled", High, at, "Realtime table has RLS off",
				fmt.Sprintf("Every connected client receives every row of %s.", label),
				"Set rls_enabled: true and add select policies.")
		case t.Realtime.Old == "full":
			c.add("realtime-old-full-rls", Low, append(at, "old"), "old: full on an RLS table",
				fmt.Sprintf("DELETE events for %s are still trimmed to the primary key.", label),
				"Use old: pk, or turn RLS off if full old rows are really wanted.")
		}
	}
	if c.cfg.Realtime == nil {
		return
	}
	for i, p := range c.cfg.Realtime.Policies {
		if p.Type == "restrictive" {
			continue
		}
		for _, e := range []struct{ key, expr string }{{"using", p.Using}, {"with_check", p.WithCheck}} {
			if e.expr != "" && c.hasTrueBranch(e.expr) {
				c.add("realtime-policy-always-true", High, []any{"realtime", "policies", i, e.key},
					"Realtime policy is always true",
					"This policy has no topic condition, so every caller it applies to is allowed on every topic.",
					"Scope it, e.g. realtime.topic() like 'room:%' and auth.is_authenticated().")
			}
		}
	}
}
