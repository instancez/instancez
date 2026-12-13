package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/instancez/instancez/internal/domain"
)

const (
	maxRecordBytes   = 1 << 20
	maxKeptValueSize = 64
	errNoPK          = "Error 400: Bad Request, no primary key"
	errTooLarge      = "Error 413: Payload Too Large"
	tsLayout         = "2006-01-02T15:04:05.000Z"
)

// OldMode says how much of the old row a change carries.
type OldMode int

const (
	OldPK OldMode = iota
	OldFull
	OldPKForRLSDelete
)

type Column struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type TableMeta struct {
	Schema, Table string
	PK, PKTypes   []string
	Columns       []Column
	RLS, OldFull  bool
}

type tableKey struct{ Schema, Table string }

func (m TableMeta) colType(col string) (string, bool) {
	for _, c := range m.Columns {
		if c.Name == col {
			return c.Type, true
		}
	}
	return "", false
}

// newTableMetas derives per-table metadata from the config; columns follow config order.
func newTableMetas(cfg *domain.Config) map[tableKey]TableMeta {
	out := map[tableKey]TableMeta{}
	if cfg == nil {
		return out
	}
	resolve := domain.ResolverOver(cfg.Tables)
	for name, t := range cfg.Tables {
		if !t.RealtimeEnabled() {
			continue
		}
		m := TableMeta{Schema: t.EffectiveSchema(), Table: name, RLS: t.EffectiveRLSEnabled(), OldFull: t.Realtime.Old == "full"}
		for _, f := range t.Fields {
			typ := typnameOf(domain.EffectiveType(f, resolve))
			m.Columns = append(m.Columns, Column{f.Name, typ})
			if f.PrimaryKey {
				m.PK = append(m.PK, f.Name)
				m.PKTypes = append(m.PKTypes, typ)
			}
		}
		out[tableKey{m.Schema, name}] = m
	}
	return out
}

// oldModeFor picks the old-row shape for a change of the given kind.
func oldModeFor(t TableMeta, kind byte) OldMode {
	switch {
	case t.OldFull && kind == 'D' && t.RLS:
		return OldPKForRLSDelete
	case t.OldFull:
		return OldFull
	}
	return OldPK
}

func typeOfKind(kind byte) string {
	switch kind {
	case 'I':
		return "INSERT"
	case 'U':
		return "UPDATE"
	case 'D':
		return "DELETE"
	}
	return ""
}

type changeData struct {
	Schema          string          `json:"schema"`
	Table           string          `json:"table"`
	CommitTimestamp string          `json:"commit_timestamp"`
	Type            string          `json:"type"`
	Columns         []Column        `json:"columns,omitempty"`
	Record          json.RawMessage `json:"record,omitempty"`
	OldRecord       json.RawMessage `json:"old_record,omitempty"`
	Errors          []string        `json:"errors"`
}

// visible lists the columns a select exposes; primary keys are always included.
func (t TableMeta) visible(sel []string) []Column {
	if len(sel) == 0 {
		return t.Columns
	}
	var out []Column
	for _, c := range t.Columns {
		if slices.Contains(sel, c.Name) || slices.Contains(t.PK, c.Name) {
			out = append(out, c)
		}
	}
	return out
}

func (t TableMeta) pkColumns(vis []Column) []Column {
	var out []Column
	for _, c := range vis {
		if slices.Contains(t.PK, c.Name) {
			out = append(out, c)
		}
	}
	return out
}

func decodeRow(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fmt.Errorf("row is not an object")
	}
	return m, nil
}

// pickRow writes the listed columns of row in column order; keep filters values by size.
func pickRow(row map[string]json.RawMessage, cols []Column, keep func(json.RawMessage) bool) json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('{')
	first := true
	for _, c := range cols {
		v, ok := row[c.Name]
		if !ok || (keep != nil && !keep(v)) {
			continue
		}
		if !first {
			b.WriteByte(',')
		}
		first = false
		k, _ := json.Marshal(c.Name)
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes()
}

func smallValue(v json.RawMessage) bool { return len(v) <= maxKeptValueSize }

// buildData builds the shared postgres_changes data object for one change.
func buildData(tbl TableMeta, c domain.Captured, mode OldMode, sel []string) (json.RawMessage, error) {
	typ := typeOfKind(c.Kind)
	if typ == "" {
		return nil, fmt.Errorf("change kind %q has no payload", c.Kind)
	}
	d := changeData{Schema: tbl.Schema, Table: tbl.Table, CommitTimestamp: c.TS.UTC().Format(tsLayout), Type: typ}
	if len(tbl.PK) == 0 && c.Kind != 'D' {
		d.Errors = []string{errNoPK}
		return json.Marshal(d)
	}
	vis := tbl.visible(sel)
	d.Columns = vis
	var newRow, oldRow map[string]json.RawMessage
	var err error
	if c.Kind != 'D' {
		if newRow, err = decodeRow(c.New); err != nil {
			return nil, fmt.Errorf("new row: %w", err)
		}
	}
	if c.Kind != 'I' && len(c.Old) > 0 {
		if oldRow, err = decodeRow(c.Old); err != nil {
			return nil, fmt.Errorf("old row: %w", err)
		}
	} else if c.Kind == 'D' {
		return nil, fmt.Errorf("delete without old row")
	}
	oldCols := vis
	if mode != OldFull {
		oldCols = tbl.pkColumns(vis)
		if len(tbl.PK) == 0 && !tbl.RLS {
			oldCols = vis
		}
	}
	build := func(keep func(json.RawMessage) bool) {
		if newRow != nil {
			d.Record = pickRow(newRow, vis, keep)
		}
		if oldRow != nil {
			d.OldRecord = pickRow(oldRow, oldCols, keep)
		}
	}
	build(nil)
	if len(d.Record)+len(d.OldRecord) > maxRecordBytes {
		build(smallValue)
		d.Errors = []string{errTooLarge}
	}
	return json.Marshal(d)
}
