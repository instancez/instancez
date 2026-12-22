package engine

import (
	"encoding/json"
	"strings"
	"testing"
)

var testCols = map[string]string{
	"id": "int8", "n": "int4", "small": "int2", "price": "numeric", "f": "float8",
	"name": "text", "ci": "citext", "u": "uuid", "ok": "bool", "ts": "timestamptz",
	"d": "date", "j": "jsonb", "tags": "_text", "t": "time",
}

func colType(c string) (string, bool) {
	t, ok := testCols[c]
	return t, ok
}

func row(t *testing.T, js string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(js), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func mustParse(t *testing.T, s string) Filter {
	t.Helper()
	f, err := ParseFilter(s, colType)
	if err != nil {
		t.Fatalf("ParseFilter(%q): %v", s, err)
	}
	return f
}

func matches(t *testing.T, filter, rowJSON string) bool {
	t.Helper()
	return mustParse(t, filter).Match(row(t, rowJSON))
}

func wantParseErr(t *testing.T, s, contains string) {
	t.Helper()
	_, err := ParseFilter(s, colType)
	if err == nil {
		t.Fatalf("ParseFilter(%q): want error containing %q, got nil", s, contains)
	}
	if !strings.Contains(err.Error(), contains) {
		t.Fatalf("ParseFilter(%q): error %q, want it to contain %q", s, err, contains)
	}
}

func TestFilterParseOps(t *testing.T) {
	for _, s := range []string{
		"id=eq.1", "id=neq.1", "id=lt.1", "id=lte.1", "id=gt.1", "id=gte.1",
		"id=in.(1,2)", "name=like.a%", "name=ilike.a%", "name=match.^a", "name=imatch.^a",
		"name=is.null", "id=isdistinct.1", "id=not.eq.1", "name=not.in.(a,b)", "ok=is.true",
	} {
		mustParse(t, s)
	}
	for _, s := range []string{"", "   ", "\t\n"} {
		if !mustParse(t, s).Match(row(t, `{}`)) {
			t.Fatalf("empty filter %q must match everything", s)
		}
	}
	wantParseErr(t, "id=foo.1", `Error parsing `+"`filter`"+` params: ["id=foo", "1"]`)
	wantParseErr(t, "garbage", "Error parsing `filter` params")
	wantParseErr(t, "id=eq", "Error parsing `filter` params")
	wantParseErr(t, "id=not.1", "Error parsing `filter` params")
	wantParseErr(t, "name=is.maybe", "invalid value for is filter: maybe")
	wantParseErr(t, "id=is.true", "invalid value for is filter: true")
	wantParseErr(t, "name=like.abc\\", "Error parsing `filter` params")
	wantParseErr(t, "name=match.(a)\\1", "Error parsing `filter` params")
	wantParseErr(t, "name=match.(?=a)b", "Error parsing `filter` params")
	wantParseErr(t, "name=match.(?<=a)b", "Error parsing `filter` params")
	wantParseErr(t, "id=like.1", "not supported for type int8")
	wantParseErr(t, "j=lt.1", "not supported for type jsonb")
	wantParseErr(t, "tags=in.(a)", "not supported for type _text")
}

func TestFilterParseIn(t *testing.T) {
	wantParseErr(t, "id=in.()", "Error parsing `filter` params")
	wantParseErr(t, "id=in.1,2", "`in` filter value must be wrapped by parentheses")
	wantParseErr(t, "id=in.(1,2", "Error parsing `filter` params")
	wantParseErr(t, "id=in.(1)x", "Error parsing `filter` params")
	mustParse(t, "id=in.(1)")
	mk := func(n int) string {
		v := make([]string, n)
		for i := range v {
			v[i] = "1"
		}
		return "id=in.(" + strings.Join(v, ",") + ")"
	}
	mustParse(t, mk(100))
	wantParseErr(t, mk(101), "too many values for `in` filter. Maximum 100")
	f := mustParse(t, `name=in.("a,b","c)d","e\"f","g\\h")`)
	for _, v := range []string{"a,b", "c)d", `e"f`, `g\h`} {
		if !f.Match(row(t, `{"name":`+string(mustJSON(v))+`}`)) {
			t.Fatalf("in should match %q", v)
		}
	}
	if f.Match(row(t, `{"name":"a"}`)) || f.Match(row(t, `{"name":"b"}`)) {
		t.Fatal("quoted comma must not split")
	}
	if !mustParse(t, `name=in.("")`).Match(row(t, `{"name":""}`)) {
		t.Fatal("empty quoted string matches empty text")
	}
}

func TestFilterParseInSeparators(t *testing.T) {
	for _, s := range []string{`name=in.("a"x)`, `name=in.("a""b")`, `name=in.("a" ,b)`, `name=in.(a,)`, `name=in.(a,,b)`, `name=in.( )`, `name=in.(,a)`} {
		wantParseErr(t, s, "Error parsing `filter` params")
	}
	mustParse(t, `name=in.("a","b")`)
	if !matches(t, `id=in.( 1 , 2 )`, `{"id":2}`) || !matches(t, `u=in.( a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11 )`, `{"u":"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"}`) {
		t.Fatal("unquoted in-elements are trimmed")
	}
	if !matches(t, `name=in.( a ,"")`, `{"name":"a"}`) || !matches(t, `name=in.(a,"")`, `{"name":""}`) {
		t.Fatal("text trim and quoted empty")
	}
	if matches(t, `name=in.(" a")`, `{"name":"a"}`) {
		t.Fatal("quoted whitespace preserved")
	}
}

func TestFilterMiscFixes(t *testing.T) {
	if !matches(t, "name=match.a.b", "{\"name\":\"a\\nb\"}") {
		t.Fatal("match dot matches newline")
	}
	if !matches(t, "name=imatch.A.B", "{\"name\":\"a\\nb\"}") {
		t.Fatal("imatch dot matches newline")
	}
}

func TestFilterOidAndTimes(t *testing.T) {
	testCols["o"] = "oid"
	defer delete(testCols, "o")
	mustParse(t, "o=eq.4294967295")
	wantParseErr(t, "o=eq.4294967296", "invalid input for type oid")
	wantParseErr(t, "o=eq.-1", "invalid input for type oid")
	cases := []struct {
		f, row string
		want   bool
	}{
		{"ts=eq.2026-01-01T02:00:00+0200", `{"ts":"2026-01-01T00:00:00+00:00"}`, true},
		{"ts=eq.2026-01-01 02:00:00+0200", `{"ts":"2026-01-01T00:00:00+00:00"}`, true},
		{"ts=gt.2026-01-01", `{"ts":"infinity"}`, true},
		{"ts=lt.2026-01-01", `{"ts":"-infinity"}`, true},
		{"ts=eq.infinity", `{"ts":"infinity"}`, true},
		{"ts=lt.infinity", `{"ts":"2026-01-01T00:00:00Z"}`, true},
		{"ts=gt.-infinity", `{"ts":"2026-01-01T00:00:00Z"}`, true},
	}
	for _, c := range cases {
		if got := matches(t, c.f, c.row); got != c.want {
			t.Errorf("%s on %s = %v, want %v", c.f, c.row, got, c.want)
		}
	}
}

func TestFilterParseEmptySegments(t *testing.T) {
	const msg = "filter must not contain empty segments (check for extra commas)"
	for _, s := range []string{"id=eq.1,,n=eq.2", ",id=eq.1", "id=eq.1,", ","} {
		wantParseErr(t, s, msg)
	}
	f := mustParse(t, "id=eq.1,n=gt.5,name=eq.x")
	if !f.Match(row(t, `{"id":1,"n":6,"name":"x"}`)) {
		t.Fatal("all conds true must match")
	}
	for _, r := range []string{`{"id":2,"n":6,"name":"x"}`, `{"id":1,"n":5,"name":"x"}`, `{"id":1,"n":6,"name":"y"}`} {
		if f.Match(row(t, r)) {
			t.Fatalf("AND must fail on %s", r)
		}
	}
	if !matches(t, `name=eq."a,b",id=eq.1`, `{"name":"a,b","id":1}`) {
		t.Fatal("quoted comma then second cond")
	}
}

func TestFilterParseUnicode(t *testing.T) {
	if !matches(t, "name=eq.héllo日本🙂", `{"name":"héllo日本🙂"}`) {
		t.Fatal("unicode eq")
	}
	if matches(t, "name=eq.é", `{"name":"é"}`) {
		t.Fatal("no normalization: bytewise compare")
	}
	if !matches(t, "name=like.日_🙂%", `{"name":"日本🙂xyz"}`) {
		t.Fatal("_ matches one code point")
	}
	if matches(t, "name=eq.a%2Cb", `{"name":"a,b"}`) {
		t.Fatal("no URL decoding")
	}
	if !matches(t, "name=eq.a%2Cb", `{"name":"a%2Cb"}`) {
		t.Fatal("raw percent kept")
	}
	wantParseErr(t, "name=eq.\xff\xfe", "Error parsing `filter` params")
}

func TestFilterParseNullBytes(t *testing.T) {
	wantParseErr(t, "name=eq.a\x00b", "Error parsing `filter` params")
	wantParseErr(t, "name=in.(\"a\x00\")", "Error parsing `filter` params")
}

func TestFilterUnknownColumn(t *testing.T) {
	wantParseErr(t, "x=eq.1", "invalid column for filter x")
	wantParseErr(t, "id=eq.1,x=eq.1", "invalid column for filter x")
	wantParseErr(t, "=eq.1", "invalid column for filter ")
}

func TestFilterCastErrors(t *testing.T) {
	wantParseErr(t, "id=eq.9223372036854775808", `invalid input for type int8: "9223372036854775808"`)
	wantParseErr(t, "id=eq.-9223372036854775809", "invalid input for type int8")
	mustParse(t, "id=eq.9223372036854775807")
	mustParse(t, "id=eq.-9223372036854775808")
	wantParseErr(t, "n=eq.2147483648", "invalid input for type int4")
	wantParseErr(t, "small=eq.32768", "invalid input for type int2")
	wantParseErr(t, "id=eq.abc", `Error parsing `+"`filter`"+` params: invalid input for type int8: "abc"`)
	wantParseErr(t, "id=eq.1.5", "invalid input for type int8")
	wantParseErr(t, "id=eq.", "invalid input for type int8")
	wantParseErr(t, "id=eq.NaN", "invalid input for type int8")
	wantParseErr(t, "id=eq.Infinity", "invalid input for type int8")
	wantParseErr(t, "u=eq.not-a-uuid", "invalid input for type uuid")
	wantParseErr(t, "ts=eq.yesterday", "invalid input for type timestamptz")
	wantParseErr(t, "d=eq.2026-13-45", "invalid input for type date")
	wantParseErr(t, "ok=eq.maybe", "invalid input for type bool")
	wantParseErr(t, "price=eq.1e9999", "invalid input for type numeric")
	wantParseErr(t, "price=eq.abc", "invalid input for type numeric")
	wantParseErr(t, "j=eq.{bad", "invalid input for type jsonb")
	wantParseErr(t, "id=in.(1,x)", "invalid input for type int8")
	wantParseErr(t, "name=eq."+strings.Repeat("a", 1<<20), "filter too long")
	wantParseErr(t, "price=eq."+strings.Repeat("9", 5000), "")
}

func TestFilterEvalNumeric(t *testing.T) {
	cases := []struct {
		f, row string
		want   bool
	}{
		{"id=eq.9223372036854775807", `{"id":9223372036854775807}`, true},
		{"id=lt.9223372036854775807", `{"id":9223372036854775806}`, true},
		{"id=gt.-9223372036854775808", `{"id":-9223372036854775807}`, true},
		{"id=eq.9223372036854775806", `{"id":9223372036854775807}`, false},
		{"id=eq.10", `{"id":"10"}`, true},
		{"id=eq.10", `{"id":"abc"}`, false},
		{"id=gt.9", `{"id":10}`, true},
		{"id=lt.9", `{"id":10}`, false},
		{"id=gte.10", `{"id":10}`, true},
		{"id=lte.10", `{"id":10}`, true},
		{"price=eq.0.3", `{"price":0.3}`, true},
		{"price=eq.0.3", `{"price":0.30000000000000004}`, false},
		{"price=eq.0.30000000000000004", `{"price":0.30000000000000004}`, true},
		{"price=eq.1e2", `{"price":100}`, true},
		{"price=eq.100.00", `{"price":100}`, true},
		{"price=gt.0", `{"price":1e-7}`, true},
		{"f=eq.NaN", `{"f":"NaN"}`, true},
		{"f=eq.nan", `{"f":"NaN"}`, true},
		{"f=gt.1e308", `{"f":"NaN"}`, true},
		{"f=gt.Infinity", `{"f":"NaN"}`, true},
		{"f=lt.NaN", `{"f":"Infinity"}`, true},
		{"f=lt.NaN", `{"f":"NaN"}`, false},
		{"f=eq.Infinity", `{"f":"Infinity"}`, true},
		{"f=eq.-Infinity", `{"f":"-Infinity"}`, true},
		{"f=lt.-1e308", `{"f":"-Infinity"}`, true},
		{"f=gt.1e308", `{"f":"Infinity"}`, true},
		{"f=eq.Infinity", `{"f":"-Infinity"}`, false},
		{"f=eq.NaN", `{"f":1}`, false},
		{"f=eq.1.5", `{"f":1.5}`, true},
		{"price=eq.0", `{"price":-0}`, true},
		{"n=eq.5", `{"n":5.0}`, true},
		{"name=lt.b", `{"name":"a"}`, true},
		{"name=lt.10", `{"name":"9"}`, false},
		{"name=lt.9", `{"name":"10"}`, true},
		{"ci=eq.ABC", `{"ci":"abc"}`, true},
		{"name=eq.ABC", `{"name":"abc"}`, false},
		{"name=gt.Z", `{"name":"a"}`, true},
		{"u=eq.A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11", `{"u":"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"}`, true},
		{"u=eq.a0eebc999c0b4ef8bb6d6bb9bd380a11", `{"u":"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"}`, true},
		{"ok=eq.t", `{"ok":true}`, true},
		{"ok=eq.0", `{"ok":true}`, false},
		{"ok=eq.false", `{"ok":false}`, true},
		{"ok=eq.TRUE", `{"ok":true}`, true},
		{"ts=gt.2026-01-01T00:00:00Z", `{"ts":"2026-01-01T00:00:01+00:00"}`, true},
		{"ts=eq.2026-01-01T02:00:00+02:00", `{"ts":"2026-01-01T00:00:00+00:00"}`, true},
		{"ts=eq.2026-01-01 00:00:00+00", `{"ts":"2026-01-01T00:00:00.000000+00:00"}`, true},
		{"ts=lt.2026-01-01", `{"ts":"2025-12-31T23:59:59.999999+00:00"}`, true},
		{"d=eq.2026-12-12", `{"d":"2026-12-12"}`, true},
		{"d=gt.2026-12-12", `{"d":"2026-12-13"}`, true},
		{"j=eq.\"{\\\"a\\\":1,\\\"b\\\":[1,2]}\"", `{"j":{"b":[1,2],"a":1}}`, true},
		{"j=neq.{\"a\":1}", `{"j":{"a":2}}`, true},
		{"j=eq.1", `{"j":1}`, true},
		{"tags=eq.\"[\\\"a\\\",\\\"b\\\"]\"", `{"tags":["a","b"]}`, true},
		{"tags=neq.\"[\\\"a\\\"]\"", `{"tags":["a","b"]}`, true},
		{"t=eq.12:00:00", `{"t":"12:00:00"}`, true},
		{"id=neq.1", `{"id":2}`, true},
	}
	for _, c := range cases {
		if got := matches(t, c.f, c.row); got != c.want {
			t.Errorf("%s on %s = %v, want %v", c.f, c.row, got, c.want)
		}
	}
}

func TestFilterEvalNullSemantics(t *testing.T) {
	nulls := []string{`{"id":null}`, `{}`}
	for _, r := range nulls {
		for _, f := range []string{
			"id=eq.1", "id=neq.1", "id=lt.1", "id=gt.1", "id=in.(1,2)",
			"id=not.eq.1", "id=not.in.(1)", "id=not.lt.1", "name=like.%", "name=not.like.x",
			"name=match..*", "id=is.not_null", "id=not.is.null",
		} {
			if matches(t, f, r) {
				t.Errorf("%s on %s must be false", f, r)
			}
		}
		for _, f := range []string{"id=is.null", "id=is.unknown", "id=not.is.not_null", "id=isdistinct.1", "id=not.isdistinct.1"} {
			want := f != "id=not.isdistinct.1"
			if got := matches(t, f, r); got != want {
				t.Errorf("%s on %s = %v, want %v", f, r, got, want)
			}
		}
	}
	if !matches(t, "id=is.not_null", `{"id":1}`) || !matches(t, "id=not.is.null", `{"id":1}`) || matches(t, "id=is.null", `{"id":1}`) {
		t.Fatal("is null on non-null")
	}
	if !matches(t, "ok=is.true", `{"ok":true}`) || matches(t, "ok=is.true", `{"ok":false}`) || matches(t, "ok=is.true", `{"ok":null}`) {
		t.Fatal("is true")
	}
	if !matches(t, "ok=is.false", `{"ok":false}`) || !matches(t, "ok=not.is.true", `{"ok":false}`) {
		t.Fatal("is false / not is true")
	}
	if !matches(t, "id=not.eq.1", `{"id":2}`) || matches(t, "id=not.eq.1", `{"id":1}`) {
		t.Fatal("not.eq")
	}
	if !matches(t, "id=not.in.(1,2)", `{"id":3}`) || matches(t, "id=not.in.(1,2)", `{"id":2}`) {
		t.Fatal("not.in")
	}
	if !matches(t, "name=eq.null", `{"name":"null"}`) || matches(t, "name=eq.null", `{"name":null}`) {
		t.Fatal("string null is a value")
	}
}

func TestFilterEvalLikeEscapes(t *testing.T) {
	cases := []struct {
		f, row string
		want   bool
	}{
		{"name=like.a%c", `{"name":"abbbc"}`, true},
		{"name=like.a%c", `{"name":"abbbcd"}`, false},
		{"name=like.a_c", `{"name":"abc"}`, true},
		{"name=like.a_c", `{"name":"ac"}`, false},
		{"name=like.a.c", `{"name":"abc"}`, false},
		{"name=like.a.c", `{"name":"a.c"}`, true},
		{"name=like.a*", `{"name":"aaa"}`, false},
		{"name=like.(a)", `{"name":"(a)"}`, true},
		{"name=like.a\\%b", `{"name":"a%b"}`, true},
		{"name=like.a\\%b", `{"name":"axb"}`, false},
		{"name=like.a\\_b", `{"name":"a_b"}`, true},
		{"name=like.a\\_b", `{"name":"axb"}`, false},
		{"name=like.a\\\\b", `{"name":"a\\b"}`, true},
		{"name=like.%", `{"name":""}`, true},
		{"name=like.%a%", `{"name":"x\na\ny"}`, true},
		{"name=like.A%", `{"name":"abc"}`, false},
		{"name=ilike.A%", `{"name":"abc"}`, true},
		{"name=not.like.a%", `{"name":"xbc"}`, true},
		{"name=like.^a$", `{"name":"a"}`, false},
		{"ci=like.A%", `{"ci":"abc"}`, true},
	}
	for _, c := range cases {
		if got := matches(t, c.f, c.row); got != c.want {
			t.Errorf("%s on %s = %v, want %v", c.f, c.row, got, c.want)
		}
	}
}

func TestFilterEvalMatchRE2(t *testing.T) {
	if !matches(t, "name=match.^a.c$", `{"name":"abc"}`) || matches(t, "name=match.^a.c$", `{"name":"abcd"}`) {
		t.Fatal("match")
	}
	if matches(t, "name=match.^A", `{"name":"abc"}`) || !matches(t, "name=imatch.^A", `{"name":"abc"}`) {
		t.Fatal("case sensitivity")
	}
	if !matches(t, "name=match.b", `{"name":"abc"}`) {
		t.Fatal("unanchored")
	}
	if !matches(t, `name=match.[a-c]{2}`, `{"name":"xab"}`) {
		t.Fatal("class")
	}
	wantParseErr(t, `name=match.(a)\1`, "Error parsing `filter` params")
	wantParseErr(t, `name=match.(?!a)`, "Error parsing `filter` params")
	wantParseErr(t, `name=match.[`, "Error parsing `filter` params")
	wantParseErr(t, `name=match.a{1001}`, "Error parsing `filter` params")
}

func TestFilterEvalIsDistinct(t *testing.T) {
	cases := []struct {
		f, row string
		want   bool
	}{
		{"id=isdistinct.1", `{"id":1}`, false},
		{"id=isdistinct.1", `{"id":2}`, true},
		{"id=isdistinct.1", `{"id":null}`, true},
		{"id=isdistinct.1", `{}`, true},
		{"id=not.isdistinct.1", `{"id":1}`, true},
		{"id=not.isdistinct.1", `{"id":null}`, false},
		{"name=isdistinct.a", `{"name":"a"}`, false},
	}
	for _, c := range cases {
		if got := matches(t, c.f, c.row); got != c.want {
			t.Errorf("%s on %s = %v, want %v", c.f, c.row, got, c.want)
		}
	}
}

func TestFilterEvalMissingColumn(t *testing.T) {
	if matches(t, "id=eq.1", `{"other":1}`) {
		t.Fatal("missing is NULL, eq false")
	}
	if !matches(t, "id=is.null", `{"other":1}`) {
		t.Fatal("missing is NULL")
	}
	if matches(t, "id=eq.1,name=eq.a", `{"name":"a"}`) {
		t.Fatal("AND with missing")
	}
	var zero Filter
	if !zero.Match(nil) {
		t.Fatal("zero filter matches nil row")
	}
	if mustParse(t, "id=eq.1").Match(nil) {
		t.Fatal("nil row must not match, nor panic")
	}
}

func TestFilterEvalWrongRowType(t *testing.T) {
	for _, c := range [][2]string{
		{"id=eq.1", `{"id":{"a":1}}`}, {"id=eq.1", `{"id":[1]}`}, {"ok=eq.true", `{"ok":"x"}`},
		{"ts=eq.2026-01-01", `{"ts":5}`}, {"u=eq.a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11", `{"u":5}`}, {"name=eq.a", `{"name":5}`},
		{"id=eq.1", `{"id":` + strings.Repeat("9", 5000) + `}`},
	} {
		if matches(t, c[0], c[1]) {
			t.Errorf("%s on %.60s must not match", c[0], c[1])
		}
	}
}

func FuzzFilterParse(f *testing.F) {
	for _, s := range []string{
		"id=eq.1", "id=in.(1,2)", `name=in.("a,b",c)`, "id=not.eq.1,,", "name=like.a%_\\", "name=match.(a)\\1",
		"=", ",", "id=eq.\"", "id=in.(", "f=eq.NaN", "ts=eq.2026-01-01", "j=eq.{", "\x00", "id=in.(\"\\", "price=eq.1e999",
	} {
		f.Add(s)
	}
	rows := []map[string]json.RawMessage{
		nil, {}, {"id": json.RawMessage(`1`), "name": json.RawMessage(`"a"`), "f": json.RawMessage(`"NaN"`), "j": json.RawMessage(`{"a":1}`)},
		{"id": json.RawMessage(`null`), "ts": json.RawMessage(`"2026-01-01T00:00:00Z"`)},
	}
	f.Fuzz(func(t *testing.T, s string) {
		flt, err := ParseFilter(s, colType)
		if err != nil {
			return
		}
		for _, r := range rows {
			flt.Match(r)
		}
	})
}
