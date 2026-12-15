package engine

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/domain"
)

var testTS = time.Date(2026, 12, 12, 10, 0, 0, 123_000_000, time.UTC)

func msgMeta() TableMeta {
	return TableMeta{
		Schema: "public", Table: "messages", PK: []string{"id"}, PKTypes: []string{"int8"},
		Columns: []Column{{"id", "int8"}, {"body", "text"}, {"room", "int4"}},
	}
}

func chg(kind byte, newJSON, oldJSON string) domain.Captured {
	c := domain.Captured{Kind: kind, Schema: "public", Table: "messages", TS: testTS, Total: 1}
	if newJSON != "" {
		c.New = json.RawMessage(newJSON)
	}
	if oldJSON != "" {
		c.Old = json.RawMessage(oldJSON)
	}
	return c
}

func mustData(t *testing.T, tbl TableMeta, c domain.Captured, mode OldMode, sel []string) string {
	t.Helper()
	b, err := buildData(tbl, c, mode, sel)
	if err != nil {
		t.Fatalf("buildData: %v", err)
	}
	return string(b)
}

const cols3 = `[{"name":"id","type":"int8"},{"name":"body","type":"text"},{"name":"room","type":"int4"}]`

func TestPayloadInsertUpdateDelete(t *testing.T) {
	row := `{"id":7,"body":"hi","room":5}`
	old := `{"id":7,"body":"yo","room":5}`
	head := `{"schema":"public","table":"messages","commit_timestamp":"2026-12-12T10:00:00.123Z",`
	for name, tc := range map[string]struct {
		c    domain.Captured
		want string
	}{
		"insert": {chg('I', row, ""), head + `"type":"INSERT","columns":` + cols3 + `,"record":` + row + `,"errors":null}`},
		"update": {chg('U', row, old), head + `"type":"UPDATE","columns":` + cols3 + `,"record":` + row + `,"old_record":{"id":7},"errors":null}`},
		"delete": {chg('D', "", old), head + `"type":"DELETE","columns":` + cols3 + `,"old_record":{"id":7},"errors":null}`},
	} {
		if got := mustData(t, msgMeta(), tc.c, OldPK, nil); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, tc.want)
		}
	}
}

func TestPayloadOldPKDefault(t *testing.T) {
	got := mustData(t, msgMeta(), chg('U', `{"id":7,"body":"b","room":1}`, `{"id":7,"body":"a","room":1}`), OldPK, nil)
	if !strings.Contains(got, `"old_record":{"id":7}`) {
		t.Fatalf("got %s", got)
	}
}

func TestPayloadOldFull(t *testing.T) {
	got := mustData(t, msgMeta(), chg('U', `{"id":7,"body":"b","room":1}`, `{"id":7,"body":"a","room":1}`), OldFull, nil)
	if !strings.Contains(got, `"old_record":{"id":7,"body":"a","room":1}`) {
		t.Fatalf("got %s", got)
	}
}

func TestPayloadDeleteRLSTrimsToPK(t *testing.T) {
	tbl := msgMeta()
	tbl.RLS, tbl.OldFull = true, true
	c := chg('D', "", `{"id":7,"body":"secret","room":1}`)
	if m := oldModeFor(tbl, 'D'); m != OldPKForRLSDelete {
		t.Fatalf("mode = %v", m)
	}
	got := mustData(t, tbl, c, oldModeFor(tbl, 'D'), nil)
	if !strings.Contains(got, `"old_record":{"id":7}`) || strings.Contains(got, "secret") {
		t.Fatalf("leaked: %s", got)
	}
}

func TestOldModeFor(t *testing.T) {
	for name, tc := range map[string]struct {
		rls, full bool
		kind      byte
		want      OldMode
	}{
		"default pk":          {false, false, 'U', OldPK},
		"full update":         {false, true, 'U', OldFull},
		"full delete":         {false, true, 'D', OldFull},
		"rls full update":     {true, true, 'U', OldFull},
		"rls full delete":     {true, true, 'D', OldPKForRLSDelete},
		"rls default delete":  {true, false, 'D', OldPK},
		"plain default no-op": {false, false, 'D', OldPK},
	} {
		tbl := TableMeta{RLS: tc.rls, OldFull: tc.full}
		if got := oldModeFor(tbl, tc.kind); got != tc.want {
			t.Errorf("%s: got %v want %v", name, got, tc.want)
		}
	}
}

func noPK() TableMeta {
	return TableMeta{Schema: "public", Table: "messages", Columns: []Column{{"body", "text"}, {"room", "int4"}}}
}

func TestPayloadNoPKOnlyErrors(t *testing.T) {
	want := `{"schema":"public","table":"messages","commit_timestamp":"2026-12-12T10:00:00.123Z","type":"%s","errors":["Error 400: Bad Request, no primary key"]}`
	for kind, typ := range map[byte]string{'I': "INSERT", 'U': "UPDATE"} {
		for _, rls := range []bool{false, true} {
			tbl := noPK()
			tbl.RLS = rls
			got := mustData(t, tbl, chg(kind, `{"body":"x","room":1}`, `{"body":"y","room":1}`), OldPK, nil)
			if got != strings.Replace(want, "%s", typ, 1) {
				t.Errorf("%s rls=%v: got %s", typ, rls, got)
			}
		}
	}
}

func TestPayloadNoPKDelete(t *testing.T) {
	old := `{"body":"x","room":1}`
	got := mustData(t, noPK(), chg('D', "", old), OldPK, nil)
	if !strings.Contains(got, `"old_record":`+old) || !strings.Contains(got, `"errors":null`) {
		t.Fatalf("plain: %s", got)
	}
	rls := noPK()
	rls.RLS = true
	got = mustData(t, rls, chg('D', "", old), OldPKForRLSDelete, nil)
	if !strings.Contains(got, `"old_record":{}`) || strings.Contains(got, `"x"`) {
		t.Fatalf("rls: %s", got)
	}
}

func TestPayload413KeepsSmallValues(t *testing.T) {
	big := strings.Repeat("a", maxRecordBytes+1)
	small := strings.Repeat("b", 62)
	over := strings.Repeat("c", 63)
	row := `{"id":7,"body":"` + big + `","room":5}`
	got := mustData(t, msgMeta(), chg('I', row, ""), OldPK, nil)
	if strings.Contains(got, "aaaa") || !strings.Contains(got, `"errors":["Error 413: Payload Too Large"]`) ||
		!strings.Contains(got, `"record":{"id":7,"room":5}`) {
		t.Fatalf("got %.200s", got)
	}
	row = `{"id":7,"body":"` + small + `","room":"` + over + `"}`
	tbl := msgMeta()
	tbl.Columns[2].Type = "text"
	big2 := chg('U', `{"id":7,"body":"`+small+`","room":"`+over+`","pad":"`+big+`"}`, `{"id":7}`)
	tbl.Columns = append(tbl.Columns, Column{"pad", "text"})
	got = mustData(t, tbl, big2, OldPK, nil)
	if !strings.Contains(got, small) || strings.Contains(got, over) {
		t.Fatalf("a 64 byte json value must stay, a 65 byte one must go: %.300s", got)
	}
	_ = row
}

func TestPayloadUnderLimitUntouched(t *testing.T) {
	mid := strings.Repeat("a", maxRecordBytes/2)
	got := mustData(t, msgMeta(), chg('I', `{"id":7,"body":"`+mid+`","room":5}`, ""), OldPK, nil)
	if !strings.Contains(got, mid) || !strings.Contains(got, `"errors":null`) {
		t.Fatal("record under the cap must pass whole")
	}
}

func TestPayloadSelectColumns(t *testing.T) {
	row := `{"id":7,"body":"hi","room":5}`
	got := mustData(t, msgMeta(), chg('U', row, `{"id":7,"body":"yo","room":5}`), OldFull, []string{"room"})
	for _, want := range []string{
		`"columns":[{"name":"id","type":"int8"},{"name":"room","type":"int4"}]`,
		`"record":{"id":7,"room":5}`, `"old_record":{"id":7,"room":5}`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	if strings.Contains(got, "body") {
		t.Errorf("unselected column leaked: %s", got)
	}
	if got := mustData(t, msgMeta(), chg('I', row, ""), OldPK, []string{"nope"}); !strings.Contains(got, `"record":{"id":7}`) {
		t.Errorf("unknown select column must leave only the pk: %s", got)
	}
	if got := mustData(t, msgMeta(), chg('I', row, ""), OldPK, []string{}); !strings.Contains(got, `"body":"hi"`) {
		t.Errorf("empty select means all columns: %s", got)
	}
}

func TestPayloadSelectOnCompositePK(t *testing.T) {
	tbl := TableMeta{Schema: "public", Table: "messages", PK: []string{"a", "b"}, Columns: []Column{{"a", "int4"}, {"b", "int4"}, {"c", "text"}}}
	got := mustData(t, tbl, chg('I', `{"a":1,"b":2,"c":"x"}`, ""), OldPK, []string{"c"})
	if !strings.Contains(got, `"record":{"a":1,"b":2,"c":"x"}`) {
		t.Fatal(got)
	}
	got = mustData(t, tbl, chg('D', "", `{"a":1,"b":2,"c":"x"}`), OldPK, nil)
	if !strings.Contains(got, `"old_record":{"a":1,"b":2}`) {
		t.Fatal(got)
	}
}

func TestPayloadCommitTimestampFormat(t *testing.T) {
	for name, tc := range map[string]struct {
		ts   time.Time
		want string
	}{
		"utc ms":        {testTS, "2026-12-12T10:00:00.123Z"},
		"zero ms":       {time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), "2026-01-02T03:04:05.000Z"},
		"other zone":    {time.Date(2026, 12, 12, 12, 0, 0, 5_000_000, time.FixedZone("x", 7200)), "2026-12-12T10:00:00.005Z"},
		"sub ms floors": {time.Date(2026, 1, 2, 3, 4, 5, 999_999_999, time.UTC), "2026-01-02T03:04:05.999Z"},
	} {
		c := chg('I', `{"id":1}`, "")
		c.TS = tc.ts
		if got := mustData(t, msgMeta(), c, OldPK, nil); !strings.Contains(got, `"commit_timestamp":"`+tc.want+`"`) {
			t.Errorf("%s: %s", name, got)
		}
	}
}

func TestPayloadErrorsNullWhenEmpty(t *testing.T) {
	got := mustData(t, msgMeta(), chg('I', `{"id":1}`, ""), OldPK, nil)
	if !strings.HasSuffix(got, `"errors":null}`) {
		t.Fatal(got)
	}
}

func TestPayloadColumnsTypnames(t *testing.T) {
	cfg := &domain.Config{Tables: map[string]domain.Table{"t": {Realtime: &domain.TableRealtime{}, Fields: []domain.Field{
		{Name: "id", Type: "bigserial", PrimaryKey: true}, {Name: "n", Type: "int"}, {Name: "at", Type: "timestamptz"},
		{Name: "tags", Type: "text[]"}, {Name: "x", Type: "double precision"}, {Name: "j", Type: "jsonb"}, {Name: "v", Type: "varchar(20)"},
	}}}}
	tbl, ok := newTableMetas(cfg)[tableKey{"public", "t"}]
	if !ok {
		t.Fatal("table missing")
	}
	var got []string
	for _, c := range tbl.Columns {
		got = append(got, c.Name+":"+c.Type)
	}
	want := "id:int8 n:int4 at:timestamptz tags:_text x:float8 j:jsonb v:varchar"
	if strings.Join(got, " ") != want {
		t.Fatalf("got %v", got)
	}
	if len(tbl.PK) != 1 || tbl.PK[0] != "id" || tbl.PKTypes[0] != "int8" {
		t.Fatalf("pk = %v %v", tbl.PK, tbl.PKTypes)
	}
}

func TestPayloadInt8KeepsPrecision(t *testing.T) {
	got := mustData(t, msgMeta(), chg('I', `{"id":9007199254740993,"body":"x","room":1}`, ""), OldPK, nil)
	if !strings.Contains(got, `"id":9007199254740993`) {
		t.Fatalf("int8 must stay a JSON number with full digits: %s", got)
	}
}

func TestPayloadValueShapesPassThrough(t *testing.T) {
	tbl := TableMeta{Schema: "public", Table: "messages", PK: []string{"id"}, Columns: []Column{{"id", "int8"}, {"j", "jsonb"}, {"u", "text"}, {"n", "text"}}}
	row := `{"id":1,"j":{"a":[1,2,{"b":null}]},"u":"h\u00e9llo \ud83d\ude00","n":null}`
	got := mustData(t, tbl, chg('I', row, ""), OldPK, nil)
	if !strings.Contains(got, `"record":`+row) {
		t.Fatalf("got %s", got)
	}
}

func TestPayloadBadInput(t *testing.T) {
	for name, c := range map[string]domain.Captured{
		"unknown kind":   chg('B', `{"id":1}`, ""),
		"insert no row":  chg('I', "", ""),
		"corrupt json":   chg('I', `{"id":`, ""),
		"not an object":  chg('I', `[1,2]`, ""),
		"delete no old":  chg('D', "", ""),
		"update no new":  chg('U', "", `{"id":1}`),
		"marker kind":    chg('X', "", ""),
		"corrupt old":    chg('U', `{"id":1}`, `{`),
		"null new value": chg('I', `null`, ""),
	} {
		if _, err := buildData(msgMeta(), c, OldPK, nil); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestPayloadUpdateWithoutOldOmitsOldRecord(t *testing.T) {
	got := mustData(t, msgMeta(), chg('U', `{"id":1}`, ""), OldPK, nil)
	if strings.Contains(got, "old_record") {
		t.Fatalf("got %s", got)
	}
}
