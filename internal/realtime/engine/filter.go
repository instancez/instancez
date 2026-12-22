package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxFilterLen   = 8192
	maxInValues    = 100
	maxNumericText = 1000
)

type Filter struct{ conds []cond }

type ColumnType func(col string) (typname string, ok bool)

type kind int

const (
	kInt kind = iota
	kNum
	kText
	kCitext
	kUUID
	kBool
	kTime
	kJSON
	kOpaque
)

type value struct {
	n numeric
	s string
	b bool
	t time.Time
}

type cond struct {
	col    string
	typ    string
	kind   kind
	op     string
	negate bool
	vals   []value
	re     *regexp.Regexp
	isKind string
}

type numeric struct {
	class int // -1 -inf, 0 finite, 1 +inf, 2 NaN
	r     *big.Rat
}

func (a numeric) cmp(b numeric) int {
	if a.class != b.class {
		if a.class < b.class {
			return -1
		}
		return 1
	}
	if a.class == 0 {
		return a.r.Cmp(b.r)
	}
	return 0
}

var (
	errEmptySegment = errors.New("filter must not contain empty segments (check for extra commas)")
	errInParens     = errors.New("`in` filter value must be wrapped by parentheses")
	errTooManyIn    = fmt.Errorf("too many values for `in` filter. Maximum %d", maxInValues)
	numRe           = regexp.MustCompile(`^[+-]?([0-9]+\.?[0-9]*|\.[0-9]+)([eE][+-]?[0-9]{1,3})?$`)
)

func syntaxErr(s string) error {
	parts := strings.Split(s, ".")
	for i, p := range parts {
		parts[i] = strconv.Quote(p)
	}
	return fmt.Errorf("Error parsing `filter` params: [%s]", strings.Join(parts, ", "))
}

func filterErr(format string, a ...any) error {
	return fmt.Errorf("Error parsing `filter` params: "+format, a...)
}

func kindOf(typ string) kind {
	switch typ {
	case "int2", "int4", "int8", "oid":
		return kInt
	case "numeric", "float4", "float8":
		return kNum
	case "text", "varchar", "bpchar", "name", "char":
		return kText
	case "citext":
		return kCitext
	case "uuid":
		return kUUID
	case "bool":
		return kBool
	case "timestamptz", "timestamp", "date":
		return kTime
	case "jsonb", "json":
		return kJSON
	}
	if strings.HasPrefix(typ, "_") {
		return kJSON
	}
	return kOpaque
}

func opAllowed(k kind, op string) bool {
	switch op {
	case "is", "eq", "neq":
		return true
	case "like", "ilike", "match", "imatch":
		return k == kText || k == kCitext
	}
	return k != kJSON && k != kOpaque
}

func ParseFilter(s string, cols ColumnType) (Filter, error) {
	if strings.TrimSpace(s) == "" {
		return Filter{}, nil
	}
	if len(s) > maxFilterLen {
		return Filter{}, errors.New("filter too long")
	}
	if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
		return Filter{}, syntaxErr(s)
	}
	var f Filter
	pos := 0
	for {
		c, next, err := parseCond(s, pos, cols)
		if err != nil {
			return Filter{}, err
		}
		f.conds = append(f.conds, c)
		if next == len(s) {
			return f, nil
		}
		pos = next + 1
	}
}

func parseCond(s string, pos int, cols ColumnType) (cond, int, error) {
	if pos >= len(s) || s[pos] == ',' {
		return cond{}, 0, errEmptySegment
	}
	i := strings.IndexAny(s[pos:], "=,")
	if i < 0 || s[pos+i] == ',' {
		return cond{}, 0, syntaxErr(s)
	}
	c := cond{col: s[pos : pos+i]}
	rest := pos + i + 1
	if strings.HasPrefix(s[rest:], "not.") {
		c.negate = true
		rest += 4
	}
	dot := strings.IndexByte(s[rest:], '.')
	if dot < 0 {
		return cond{}, 0, syntaxErr(s)
	}
	c.op = s[rest : rest+dot]
	vstart := rest + dot + 1
	if !knownOps[c.op] {
		return cond{}, 0, syntaxErr(s)
	}

	var raws []string
	var end int
	var err error
	if c.op == "in" {
		raws, end, err = scanIn(s, vstart)
	} else {
		var raw string
		raw, end, err = scanScalar(s, vstart)
		raws = []string{raw}
	}
	if err != nil {
		return cond{}, 0, err
	}

	typ, ok := cols(c.col)
	if !ok {
		return cond{}, 0, fmt.Errorf("invalid column for filter %s", c.col)
	}
	c.typ, c.kind = typ, kindOf(typ)
	if !opAllowed(c.kind, c.op) {
		return cond{}, 0, filterErr("operator `%s` not supported for type %s", c.op, typ)
	}
	if err := c.compile(raws); err != nil {
		return cond{}, 0, err
	}
	return c, end, nil
}

var knownOps = map[string]bool{
	"eq": true, "neq": true, "lt": true, "lte": true, "gt": true, "gte": true, "in": true,
	"like": true, "ilike": true, "is": true, "match": true, "imatch": true, "isdistinct": true,
}

func scanScalar(s string, i int) (string, int, error) {
	if i < len(s) && s[i] == '"' {
		v, next, ok := readQuoted(s, i)
		if !ok || (next < len(s) && s[next] != ',') {
			return "", 0, syntaxErr(s)
		}
		return v, next, nil
	}
	end := strings.IndexByte(s[i:], ',')
	if end < 0 {
		return s[i:], len(s), nil
	}
	return s[i : i+end], i + end, nil
}

func scanIn(s string, i int) ([]string, int, error) {
	if i >= len(s) || s[i] != '(' {
		return nil, 0, errInParens
	}
	i++
	if i < len(s) && s[i] == ')' {
		return nil, 0, syntaxErr(s)
	}
	var out []string
	for {
		var v string
		if i < len(s) && s[i] == '"' {
			var ok bool
			if v, i, ok = readQuoted(s, i); !ok || i >= len(s) || (s[i] != ',' && s[i] != ')') {
				return nil, 0, syntaxErr(s)
			}
		} else {
			end := strings.IndexAny(s[i:], ",)")
			if end < 0 {
				return nil, 0, syntaxErr(s)
			}
			v, i = strings.TrimSpace(s[i:i+end]), i+end
			if v == "" {
				return nil, 0, syntaxErr(s)
			}
		}
		if out = append(out, v); len(out) > maxInValues {
			return nil, 0, errTooManyIn
		}
		if i >= len(s) {
			return nil, 0, syntaxErr(s)
		}
		i++
		if s[i-1] == ')' {
			break
		}
	}
	if i < len(s) && s[i] != ',' {
		return nil, 0, syntaxErr(s)
	}
	return out, i, nil
}

func readQuoted(s string, i int) (string, int, bool) {
	var b strings.Builder
	for i++; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
			if i >= len(s) {
				return "", 0, false
			}
			b.WriteByte(s[i])
		case '"':
			return b.String(), i + 1, true
		default:
			b.WriteByte(s[i])
		}
	}
	return "", 0, false
}

func (c *cond) compile(raws []string) error {
	switch c.op {
	case "is":
		return c.compileIs(raws[0])
	case "like", "ilike":
		re, err := likeToRegexp(raws[0], c.op == "ilike" || c.kind == kCitext)
		if err != nil {
			return filterErr("%v", err)
		}
		c.re = re
		return nil
	case "match", "imatch":
		flag := "(?s)"
		if c.op == "imatch" || c.kind == kCitext {
			flag = "(?is)"
		}
		re, err := regexp.Compile(flag + raws[0])
		if err != nil {
			return filterErr("invalid regular expression: %v", err)
		}
		c.re = re
		return nil
	}
	for _, r := range raws {
		v, ok := convert(c.kind, c.typ, r, false)
		if !ok {
			return invalidInput(c.typ, r)
		}
		c.vals = append(c.vals, v)
	}
	return nil
}

func (c *cond) compileIs(raw string) error {
	v := strings.ToLower(raw)
	switch v {
	case "null", "not_null", "unknown":
	case "true", "false":
		if c.kind != kBool {
			return fmt.Errorf("invalid value for is filter: %s", raw)
		}
	default:
		return fmt.Errorf("invalid value for is filter: %s", raw)
	}
	c.isKind = v
	return nil
}

func likeToRegexp(p string, fold bool) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("(?s")
	if fold {
		b.WriteString("i")
	}
	b.WriteString(")^")
	rs := []rune(p)
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '%':
			b.WriteString(".*")
			continue
		case '_':
			b.WriteString(".")
			continue
		case '\\':
			if i++; i >= len(rs) {
				return nil, errors.New("LIKE pattern must not end with escape character")
			}
		}
		b.WriteString(regexp.QuoteMeta(string(rs[i])))
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

func invalidInput(typ, raw string) error {
	return filterErr("invalid input for type %s: %q", typ, raw)
}

func parseNumeric(raw string, allowSpecial bool) (numeric, bool) {
	if len(raw) > maxNumericText {
		return numeric{}, false
	}
	raw = strings.TrimSpace(raw)
	if allowSpecial {
		switch strings.ToLower(raw) {
		case "nan":
			return numeric{class: 2}, true
		case "infinity", "+infinity", "inf", "+inf":
			return numeric{class: 1}, true
		case "-infinity", "-inf":
			return numeric{class: -1}, true
		}
	}
	if !numRe.MatchString(raw) {
		return numeric{}, false
	}
	r, ok := new(big.Rat).SetString(raw)
	return numeric{r: r}, ok
}

// convert turns text (a filter value, or a row JSON scalar already unquoted) into a typed value.
func convert(k kind, typ, raw string, fromRow bool) (value, bool) {
	switch k {
	case kInt:
		if fromRow {
			n, ok := parseNumeric(raw, false)
			return value{n: n}, ok
		}
		return parseInt(typ, strings.TrimSpace(raw))
	case kNum:
		n, ok := parseNumeric(raw, true)
		return value{n: n}, ok
	case kText:
		return value{s: raw}, true
	case kCitext:
		return value{s: strings.ToLower(raw)}, true
	case kUUID:
		u, ok := canonUUID(raw)
		return value{s: u}, ok
	case kBool:
		b, ok := parseBool(raw)
		return value{b: b}, ok
	case kTime:
		t, ok := parseTime(raw)
		return value{t: t}, ok
	case kJSON:
		if fromRow {
			return value{s: raw}, true
		}
		var x any
		d := json.NewDecoder(strings.NewReader(raw))
		d.UseNumber()
		if err := d.Decode(&x); err != nil || d.More() {
			return value{}, false
		}
		b, _ := json.Marshal(x)
		return value{s: string(b)}, true
	}
	return value{s: raw}, true
}

func parseInt(typ, raw string) (value, bool) {
	r := new(big.Rat)
	if typ == "oid" {
		u, err := strconv.ParseUint(raw, 10, 32)
		return value{n: numeric{r: r.SetUint64(u)}}, err == nil
	}
	bits := 64
	switch typ {
	case "int2":
		bits = 16
	case "int4":
		bits = 32
	}
	i, err := strconv.ParseInt(raw, 10, bits)
	return value{n: numeric{r: r.SetInt64(i)}}, err == nil
}

func canonUUID(s string) (string, bool) {
	h := strings.ToLower(strings.ReplaceAll(s, "-", ""))
	if len(h) != 32 || (len(s) != 32 && len(s) != 36) {
		return "", false
	}
	for _, c := range h {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], true
}

func parseBool(s string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "t", "1", "yes", "y", "on":
		return true, true
	case "false", "f", "0", "no", "n", "off":
		return false, true
	}
	return false, false
}

var timeLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999Z0700",
	"2006-01-02T15:04:05.999999999Z07",
	"2006-01-02 15:04:05.999999999Z0700",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999Z07",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02",
}

func parseTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	switch strings.ToLower(s) {
	case "infinity":
		return time.Date(math.MaxInt32, 1, 1, 0, 0, 0, 0, time.UTC), true
	case "-infinity":
		return time.Date(-math.MaxInt32, 1, 1, 0, 0, 0, 0, time.UTC), true
	}
	for _, l := range timeLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func (f Filter) Match(row map[string]json.RawMessage) bool {
	for i := range f.conds {
		if !f.conds[i].match(row) {
			return false
		}
	}
	return true
}

func (c *cond) rowValue(row map[string]json.RawMessage) (value, bool) {
	raw, present := row[c.col]
	raw = bytes.TrimSpace(raw)
	if !present || len(raw) == 0 || string(raw) == "null" {
		return value{}, false
	}
	switch c.kind {
	case kBool:
		var b bool
		if json.Unmarshal(raw, &b) != nil {
			return value{}, false
		}
		return value{b: b}, true
	case kJSON:
		var x any
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if d.Decode(&x) != nil {
			return value{}, false
		}
		b, _ := json.Marshal(x)
		return value{s: string(b)}, true
	case kInt, kNum:
		text := string(raw)
		if raw[0] == '"' {
			if json.Unmarshal(raw, &text) != nil {
				return value{}, false
			}
		}
		return convert(c.kind, c.typ, text, true)
	}
	if raw[0] != '"' {
		return value{}, false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return value{}, false
	}
	return convert(c.kind, c.typ, s, true)
}

func (c *cond) match(row map[string]json.RawMessage) bool {
	rv, notNull := c.rowValue(row)
	switch c.op {
	case "is":
		return c.matchIs(rv, notNull) != c.negate
	case "isdistinct":
		return (!notNull || c.compare(rv, c.vals[0]) != 0) != c.negate
	}
	if !notNull {
		return false
	}
	var res bool
	switch c.op {
	case "like", "ilike", "match", "imatch":
		res = c.re.MatchString(rv.s)
	case "in":
		for _, v := range c.vals {
			if c.compare(rv, v) == 0 {
				res = true
				break
			}
		}
	default:
		d := c.compare(rv, c.vals[0])
		switch c.op {
		case "eq":
			res = d == 0
		case "neq":
			res = d != 0
		case "lt":
			res = d < 0
		case "lte":
			res = d <= 0
		case "gt":
			res = d > 0
		case "gte":
			res = d >= 0
		}
	}
	return res != c.negate
}

func (c *cond) matchIs(rv value, notNull bool) bool {
	switch c.isKind {
	case "null", "unknown":
		return !notNull
	case "not_null":
		return notNull
	case "true":
		return notNull && rv.b
	default:
		return notNull && !rv.b
	}
}

func (c *cond) compare(a, b value) int {
	switch c.kind {
	case kInt, kNum:
		return a.n.cmp(b.n)
	case kBool:
		if a.b == b.b {
			return 0
		}
		if b.b {
			return -1
		}
		return 1
	case kTime:
		return a.t.Compare(b.t)
	}
	return strings.Compare(a.s, b.s)
}
