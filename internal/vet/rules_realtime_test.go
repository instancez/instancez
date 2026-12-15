package vet

import (
	"slices"
	"strings"
	"testing"
)

func rtRules(t *testing.T, src string) []string {
	t.Helper()
	return slices.DeleteFunc(vetIDs(t, src), func(id string) bool { return !strings.HasPrefix(id, "realtime-") })
}

func TestRealtimeRules(t *testing.T) {
	const scoped = "      - operations: [select]\n        using: \"auth.uid() = id\"\n"
	cases := []struct {
		name string
		src  string
		want []string
	}{
		{"healthy", tbl("    rls_enabled: true\n    realtime: true\n", idField, scoped), nil},
		{"realtime off", tbl("    rls_enabled: false\n    realtime: false\n", idField, ""), nil},
		{"absent", tbl("    rls_enabled: false\n", idField, ""), nil},
		{"no pk", tbl("    rls_enabled: true\n    realtime: true\n", "      - {name: n, type: text}\n", scoped), []string{"realtime-no-pk"}},
		{"zero fields", tbl("    rls_enabled: true\n    realtime: true\n", "", scoped), []string{"realtime-no-pk"}},
		{"rls off", tbl("    rls_enabled: false\n    realtime: true\n", idField, ""), []string{"realtime-rls-disabled"}},
		{"rls off with full is only rls-disabled", tbl("    rls_enabled: false\n    realtime:\n      old: full\n", idField, ""), []string{"realtime-rls-disabled"}},
		{"old full with rls", tbl("    rls_enabled: true\n    realtime:\n      old: full\n", idField, scoped), []string{"realtime-old-full-rls"}},
		{"old pk with rls", tbl("    rls_enabled: true\n    realtime:\n      old: pk\n", idField, scoped), nil},
		{"policy true select", "realtime:\n  policies:\n    - operations: [select]\n      using: \"true\"\n", []string{"realtime-policy-always-true"}},
		{"policy true insert", "realtime:\n  policies:\n    - operations: [insert]\n      with_check: \"( 1=1 )\"\n", []string{"realtime-policy-always-true"}},
		{"policy or true", "realtime:\n  policies:\n    - operations: [select]\n      using: \"realtime.topic() = 'a' or true\"\n", []string{"realtime-policy-always-true"}},
		{"policy scoped", "realtime:\n  policies:\n    - operations: [select]\n      using: \"realtime.topic() like 'room:%' and true\"\n", nil},
		{"policy restrictive true", "realtime:\n  policies:\n    - operations: [select]\n      using: \"true\"\n      type: restrictive\n", nil},
		{"policy false", "realtime:\n  policies:\n    - operations: [select]\n      using: \"false\"\n", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := rtRules(t, c.src)
			if !slices.Equal(got, c.want) {
				t.Fatalf("got %v want %v", got, c.want)
			}
		})
	}
}

func TestRealtimeRuleSeverities(t *testing.T) {
	src := tbl("    rls_enabled: false\n    realtime: true\n", "      - {name: n, type: text}\n", "") +
		"realtime:\n  policies:\n    - operations: [select]\n      using: \"true\"\n"
	r, err := runQuiet([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Severity{"realtime-no-pk": Medium, "realtime-rls-disabled": High, "realtime-policy-always-true": High}
	for _, f := range r.Findings {
		if sev, ok := want[f.Rule]; ok {
			if f.Severity != sev {
				t.Errorf("%s severity %v want %v", f.Rule, f.Severity, sev)
			}
			delete(want, f.Rule)
		}
	}
	if len(want) != 0 {
		t.Errorf("missing findings: %v", want)
	}
	r, _ = runQuiet([]byte(tbl("    rls_enabled: true\n    realtime:\n      old: full\n", idField, "      - operations: [select]\n        using: \"auth.uid() = id\"\n")))
	if !slices.ContainsFunc(r.Findings, func(f Finding) bool {
		return f.Rule == "realtime-old-full-rls" && f.Severity == Low && f.Path == "tables.posts.realtime.old"
	}) {
		t.Errorf("old-full finding missing: %+v", r.Findings)
	}
}

func TestRealtimeUnknownKeyFlagged(t *testing.T) {
	src := tbl("    rls_enabled: true\n    realtime: {olf: full}\n", idField, "      - operations: [select]\n        using: \"auth.uid() = id\"\n")
	r, err := runQuiet([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(r.Findings, func(f Finding) bool { return f.Rule == "unknown-key" && f.Path == "tables.posts.realtime" }) {
		t.Fatalf("unknown-key missing: %+v", r.Findings)
	}
}
