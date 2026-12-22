package config

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/instancez/instancez/internal/domain"
	"gopkg.in/yaml.v3"
)

const rtTable = "version: 1\nproject: {name: t}\ntables:\n  t:\n    rls_enabled: true\n    fields:\n      - {name: id, type: uuid, primary_key: true}\n"

func rtParse(t *testing.T, extra string) *domain.Config {
	t.Helper()
	cfg, err := ParseBytes([]byte(rtTable+extra), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func rtErrs(t *testing.T, extra string) string {
	t.Helper()
	var b strings.Builder
	for _, e := range Validate(rtParse(t, extra)) {
		b.WriteString(e.Path + ": " + e.Message + "\n")
	}
	return b.String()
}

func joinErrs(es domain.ValidationErrors) string {
	var b strings.Builder
	for _, e := range es {
		b.WriteString(e.Path + ": " + e.Message + "\n")
	}
	return b.String()
}

func wantErr(t *testing.T, extra, path string) {
	t.Helper()
	if got := rtErrs(t, extra); !strings.Contains(got, path+":") {
		t.Errorf("want error at %q, got:\n%s", path, got)
	}
}

func wantNoErr(t *testing.T, extra string) {
	t.Helper()
	if got := rtErrs(t, extra); got != "" {
		t.Errorf("want no errors, got:\n%s", got)
	}
}

func TestRealtimeShorthandTrue(t *testing.T) {
	cfg := rtParse(t, "    realtime: true\n")
	if r := cfg.Tables["t"].Realtime; r == nil || r.Old != "" || !cfg.Tables["t"].RealtimeEnabled() {
		t.Fatalf("got %+v", r)
	}
	wantNoErr(t, "    realtime: true\n")
}

func TestRealtimeShorthandFalse(t *testing.T) {
	cfg := rtParse(t, "    realtime: false\n")
	if cfg.Tables["t"].Realtime != nil || cfg.Tables["t"].RealtimeEnabled() {
		t.Fatal("false must load as nil")
	}
	if cfg := rtParse(t, "    realtime:\n"); cfg.Tables["t"].Realtime != nil {
		t.Fatal("null must load as nil")
	}
}

func TestRealtimeOldFull(t *testing.T) {
	cfg := rtParse(t, "    realtime:\n      old: full\n")
	if got := cfg.Tables["t"].Realtime.Old; got != "full" {
		t.Fatalf("old = %q", got)
	}
	wantNoErr(t, "    realtime:\n      old: full\n")
	wantNoErr(t, "    realtime:\n      old: pk\n")
}

func TestRealtimeOldInvalid(t *testing.T) {
	wantErr(t, "    realtime:\n      old: some\n", "tables.t.realtime.old")
	wantErr(t, "    realtime:\n      olf: full\n", "tables.t.realtime")
	if _, err := ParseBytes([]byte(rtTable+"    realtime: maybe\n"), "x"); err == nil {
		t.Fatal("string realtime must fail to parse")
	}
	if _, err := ParseBytes([]byte(rtTable+"    realtime:\n      old: [a]\n"), "x"); err == nil {
		t.Fatal("non-string old must fail to parse")
	}
}

func TestRealtimeLimitsZeroNegativeGarbage(t *testing.T) {
	for _, k := range []string{"messages_per_second", "channels_per_connection", "max_changes_per_tx", "max_connections"} {
		wantErr(t, "realtime:\n  limits:\n    "+k+": -1\n", "realtime.limits."+k)
	}
	for _, v := range []string{`"abc"`, `"1e3KB"`, `"NaNKB"`, `"InfMB"`, `"100"`, `"-1KB"`, `"0B"`, `"0.0001KB"`, `"1 KB"`} {
		wantErr(t, "realtime:\n  limits:\n    max_payload: "+v+"\n", "realtime.limits.max_payload")
	}
	wantNoErr(t, "realtime:\n  limits:\n    messages_per_second: 1\n")
	for _, k := range []string{"messages_per_second", "channels_per_connection", "max_changes_per_tx", "max_connections"} {
		wantErr(t, "realtime:\n  limits:\n    "+k+": 0\n", "realtime.limits."+k)
	}
	wantErr(t, "realtime:\n  limits:\n    max_payload: \"\"\n", "realtime.limits.max_payload")
	wantNoErr(t, "realtime:\n  limits: {}\n")
}

func TestRealtimeLimitsZeroEmptyJSON(t *testing.T) {
	for _, lim := range []string{`{"messages_per_second":0}`, `{"max_connections":0}`, `{"max_payload":""}`} {
		cfg, err := UnmarshalConfigJSON([]byte(`{"version":1,"project":{"name":"t"},"realtime":{"limits":` + lim + `}}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := joinErrs(Validate(cfg)); !strings.Contains(got, "realtime.limits.") {
			t.Errorf("%s: want limits error, got %q", lim, got)
		}
	}
	cfg, _ := UnmarshalConfigJSON([]byte(`{"version":1,"project":{"name":"t"},"realtime":{"limits":{}}}`))
	if got := joinErrs(Validate(cfg)); strings.Contains(got, "realtime.limits") {
		t.Errorf("empty limits flagged: %q", got)
	}
}

func TestRealtimeUnknownKeyInUnknownKeys(t *testing.T) {
	cfg := rtParse(t, "    realtime:\n      olf: full\n")
	if got := joinErrs(cfg.UnknownKeys); !strings.Contains(got, `tables.t.realtime: unknown key "olf"`) {
		t.Fatalf("yaml: %q", got)
	}
	jc, err := UnmarshalConfigJSON([]byte(`{"tables":{"t":{"realtime":{"olf":"full"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := joinErrs(jc.UnknownKeys); !strings.Contains(got, `unknown key "olf"`) {
		t.Fatalf("json: %q", got)
	}
}

func TestRealtimeMaxPayloadBounds(t *testing.T) {
	for _, v := range []string{"1B", "16MB", "3000KB", "0.5mb", "16384KB"} {
		wantNoErr(t, "realtime:\n  limits:\n    max_payload: "+v+"\n")
	}
	for _, v := range []string{"17MB", "16385KB", "1GB"} {
		wantErr(t, "realtime:\n  limits:\n    max_payload: "+v+"\n", "realtime.limits.max_payload")
	}
}

func policy(ops, ext, using, check string) string {
	s := "realtime:\n  policies:\n    - operations: [" + ops + "]\n"
	if ext != "" {
		s += "      extensions: [" + ext + "]\n"
	}
	if using != "" {
		s += "      using: \"" + using + "\"\n"
	}
	if check != "" {
		s += "      with_check: \"" + check + "\"\n"
	}
	return s
}

func TestRealtimePolicyOpsExtensions(t *testing.T) {
	const p = "realtime.policies[0]."
	wantNoErr(t, policy("select", "broadcast, presence", "realtime.topic() like 'a:%'", ""))
	wantNoErr(t, policy("insert", "persistence, broadcast", "", "auth.uid() is not null"))
	wantNoErr(t, policy("select, insert", "", "true", "true"))
	cases := []struct{ name, src, path string }{
		{"select without using", policy("select", "", "", ""), p + "using"},
		{"select with with_check", policy("select", "", "true", "true"), p + "with_check"},
		{"insert without with_check", policy("insert", "", "", ""), p + "with_check"},
		{"insert with using", policy("insert", "", "true", "true"), p + "using"},
		{"persistence on select", policy("select", "persistence", "true", ""), p + "extensions"},
		{"persistence on both ops", policy("select, insert", "persistence", "true", "true"), p + "extensions"},
		{"unknown op", policy("update", "", "true", ""), p + "operations"},
		{"empty ops", policy("", "", "true", ""), p + "operations"},
		{"unknown extension", policy("select", "presense", "true", ""), p + "extensions"},
		{"semicolon", policy("select", "", "true; drop table x", ""), p + "using"},
		{"bad type", policy("select", "", "true", "") + "      type: loud\n", p + "type"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { wantErr(t, c.src, c.path) })
	}
}

func TestRealtimePolicyWithCheckKey(t *testing.T) {
	cfg := rtParse(t, "realtime:\n  policies:\n    - operations: [insert]\n      check: \"true\"\n")
	var found bool
	for _, e := range cfg.UnknownKeys {
		found = found || strings.Contains(e.Message, `"check"`) && strings.HasPrefix(e.Path, "realtime.policies")
	}
	if !found {
		t.Fatalf("check: must be an unknown key, got %s", joinErrs(cfg.UnknownKeys))
	}
	if errs := Validate(cfg); len(errs) == 0 {
		t.Fatal("expected validation errors")
	}
}

func TestRealtimeDuplicatePolicyWarns(t *testing.T) {
	a := "    - operations: [select]\n      using: \"true\"\n"
	b := "    - operations: [select]\n      extensions: [presence, broadcast]\n      using: \"true\"\n"
	cfg := rtParse(t, "realtime:\n  policies:\n"+a+b)
	if ws := Warnings(cfg); !strings.Contains(joinErrs(ws), "realtime.policies[1]") {
		t.Fatalf("want duplicate warning, got %v", ws)
	}
	c := "    - operations: [select]\n      using: \"false\"\n"
	if ws := Warnings(rtParse(t, "realtime:\n  policies:\n"+a+c)); strings.Contains(joinErrs(ws), "realtime.policies") {
		t.Fatalf("distinct policies warned: %v", ws)
	}
}

func TestRealtimeMarshalRoundTrip(t *testing.T) {
	for _, src := range []string{"    realtime: true\n", "    realtime:\n      old: full\n"} {
		cfg := rtParse(t, src)
		out, err := yaml.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		back, err := ParseBytes(out, "x")
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if got, want := back.Tables["t"].Realtime, cfg.Tables["t"].Realtime; got == nil || got.Old != want.Old {
			t.Fatalf("round trip %q: %+v vs %+v", src, got, want)
		}
		if src == "    realtime: true\n" && !strings.Contains(string(out), "realtime: true") {
			t.Fatalf("want shorthand in output:\n%s", out)
		}
	}
	cfg := rtParse(t, "")
	out, _ := yaml.Marshal(cfg)
	if strings.Contains(string(out), "realtime") {
		t.Fatalf("absent realtime must not be emitted:\n%s", out)
	}
}

func TestRealtimeFalseMarshalsFalse(t *testing.T) {
	b, _ := json.Marshal(domain.TableRealtime{})
	if string(b) != "true" {
		t.Fatal(string(b))
	}
	var r domain.TableRealtime
	if err := json.Unmarshal([]byte("false"), &r); err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(r); string(b) != "false" {
		t.Fatalf("off must marshal false, got %s", b)
	}
}

func TestRealtimeJSONRoundTrip(t *testing.T) {
	cases := []struct{ in, wantOld, wantOut string }{
		{`true`, "", `"realtime":true`},
		{`{}`, "", `"realtime":true`},
		{`{"old":"full"}`, "full", `"realtime":{"old":"full"}`},
	}
	for _, c := range cases {
		body := `{"version":1,"project":{"name":"t"},"tables":{"t":{"realtime":` + c.in + `,"fields":[{"name":"id","type":"uuid","primary_key":true}]}}}`
		cfg, err := UnmarshalConfigJSON([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		r := cfg.Tables["t"].Realtime
		if r == nil || r.Old != c.wantOld {
			t.Fatalf("%s: got %+v", c.in, r)
		}
		out, _ := json.Marshal(cfg)
		if !strings.Contains(string(out), c.wantOut) {
			t.Fatalf("%s: want %s in %s", c.in, c.wantOut, out)
		}
	}
	for _, in := range []string{`false`, `null`} {
		body := `{"version":1,"project":{"name":"t"},"tables":{"t":{"realtime":` + in + `,"fields":[{"name":"id","type":"uuid","primary_key":true}]}}}`
		cfg, err := UnmarshalConfigJSON([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Tables["t"].Realtime != nil {
			t.Fatalf("%s must load as nil", in)
		}
		if out, _ := json.Marshal(cfg); strings.Contains(string(out), `"realtime"`) {
			t.Fatalf("nil realtime emitted: %s", out)
		}
	}
	if _, err := UnmarshalConfigJSON([]byte(`{"tables":{"t":{"realtime":"yes"}}}`)); err == nil {
		t.Fatal("string realtime must fail")
	}
}

func TestReservedSchemaRealtime(t *testing.T) {
	wantErr(t, "    schema: realtime\n", "tables.t.schema")
}

func TestRealtimeJSONSchema(t *testing.T) {
	raw, err := JSONSchema()
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	got := dig(t, s, "properties", "tables", "additionalProperties", "properties", "realtime", "anyOf")
	if alts, ok := got.([]any); !ok || len(alts) < 2 {
		t.Fatalf("realtime must be bool|object, got %v", got)
	}
	ops := dig(t, s, "properties", "realtime", "properties", "policies", "items", "properties", "operations")
	if m, _ := ops.(map[string]any)["minItems"].(float64); m != 1 {
		t.Fatalf("operations minItems = %v", m)
	}
}
