package domain

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Realtime is the top-level realtime: block.
type Realtime struct {
	PublicChannels *bool            `yaml:"public_channels,omitempty" json:"public_channels,omitempty"`
	Limits         RealtimeLimits   `yaml:"limits,omitempty" json:"limits,omitempty"`
	Policies       []RealtimePolicy `yaml:"policies,omitempty" json:"policies,omitempty"`
}

type RealtimeLimits struct {
	MessagesPerSecond     *int    `yaml:"messages_per_second,omitempty" json:"messages_per_second,omitempty"`
	MaxPayload            *string `yaml:"max_payload,omitempty" json:"max_payload,omitempty"`
	ChannelsPerConnection *int    `yaml:"channels_per_connection,omitempty" json:"channels_per_connection,omitempty"`
	MaxChangesPerTx       *int    `yaml:"max_changes_per_tx,omitempty" json:"max_changes_per_tx,omitempty"`
	MaxConnections        *int    `yaml:"max_connections,omitempty" json:"max_connections,omitempty"`
}

type RealtimePolicy struct {
	Operations []string `yaml:"operations" json:"operations"`
	Extensions []string `yaml:"extensions,omitempty" json:"extensions,omitempty"`
	Using      string   `yaml:"using,omitempty" json:"using,omitempty"`
	WithCheck  string   `yaml:"with_check,omitempty" json:"with_check,omitempty"`
	Type       string   `yaml:"type,omitempty" json:"type,omitempty"`
}

// RealtimeOldModes are the accepted old: values besides empty.
var RealtimeOldModes = []string{"pk", "full"}

// TableRealtime is a table's realtime: setting; Old is "" (pk) or "full".
type TableRealtime struct {
	Old string `yaml:"old,omitempty" json:"old,omitempty"`

	off     bool
	unknown []string
}

// UnknownKeys lists map keys the decoder did not recognize.
func (r *TableRealtime) UnknownKeys() []string {
	if r == nil {
		return nil
	}
	return r.unknown
}

func (r *TableRealtime) fromAny(v any) error {
	switch x := v.(type) {
	case nil:
		r.off = true
	case bool:
		r.off = !x
	case map[string]any:
		for k, val := range x {
			if k != "old" {
				r.unknown = append(r.unknown, k)
				continue
			}
			s, ok := val.(string)
			if !ok && val != nil {
				return fmt.Errorf("realtime.old must be a string, got %v", val)
			}
			r.Old = s
		}
		slices.Sort(r.unknown)
	default:
		return fmt.Errorf("realtime must be true, false or a mapping, got %v", v)
	}
	return nil
}

func (r *TableRealtime) UnmarshalYAML(unmarshal func(any) error) error {
	var v any
	if err := unmarshal(&v); err != nil {
		return err
	}
	return r.fromAny(v)
}

func (r *TableRealtime) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	return r.fromAny(v)
}

// Disabled reports an explicit realtime: false that config loading turns into nil.
func (r *TableRealtime) Disabled() bool { return r != nil && r.off }

func (r TableRealtime) shape() any {
	if r.off {
		return false
	}
	if r.Old == "" {
		return true
	}
	return map[string]string{"old": r.Old}
}

func (r TableRealtime) MarshalYAML() (any, error) { return r.shape(), nil }

func (r TableRealtime) MarshalJSON() ([]byte, error) { return json.Marshal(r.shape()) }

// RealtimeEnabled reports whether the table feeds realtime change events.
func (t Table) RealtimeEnabled() bool { return t.Realtime != nil && !t.Realtime.off }

// PublicChannelsEnabled defaults to true when unset.
func (r *Realtime) PublicChannelsEnabled() bool {
	return r == nil || r.PublicChannels == nil || *r.PublicChannels
}

type EffectiveLimits struct {
	MessagesPerSecond     int
	MaxPayloadBytes       int
	ChannelsPerConnection int
	MaxChangesPerTx       int
	MaxConnections        int
}

const defaultMaxPayloadBytes = 3000 << 10

// EffectiveLimits fills unset limits with the defaults.
func (r *Realtime) EffectiveLimits() EffectiveLimits {
	var l RealtimeLimits
	if r != nil {
		l = r.Limits
	}
	pick := func(v *int, def int) int {
		if v != nil && *v > 0 {
			return *v
		}
		return def
	}
	payload := defaultMaxPayloadBytes
	if l.MaxPayload != nil {
		if n := int(ParseSizeBytes(*l.MaxPayload)); n > 0 {
			payload = n
		}
	}
	return EffectiveLimits{
		MessagesPerSecond:     pick(l.MessagesPerSecond, 100),
		MaxPayloadBytes:       payload,
		ChannelsPerConnection: pick(l.ChannelsPerConnection, 100),
		MaxChangesPerTx:       pick(l.MaxChangesPerTx, 1000),
		MaxConnections:        pick(l.MaxConnections, 200),
	}
}

var sizeSuffixes = []struct {
	suffix string
	mult   int64
}{
	{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"B", 1},
}

// ParseSizeBytes parses "1MB", "500KB", "10B" or a bare byte count; unparsable input is 0.
func ParseSizeBytes(s string) int64 {
	s = strings.TrimSpace(strings.ToUpper(s))
	for _, u := range sizeSuffixes {
		if strings.HasSuffix(s, u.suffix) {
			numStr := strings.TrimSuffix(s, u.suffix)
			if n, err := strconv.ParseFloat(strings.TrimSpace(numStr), 64); err == nil {
				return int64(n * float64(u.mult))
			}
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	return 0
}

// Captured is one buffered change row drained from a committed transaction.
type Captured struct {
	Seq    int64
	Kind   byte
	Schema string
	Table  string
	New    json.RawMessage
	Old    json.RawMessage
	Total  int
	TS     time.Time
}

// Gen is a binding generation touched by a transaction's changes.
type Gen struct {
	Schema string `json:"schema_name"`
	Table  string `json:"table_name"`
	Gen    int64  `json:"gen"`
}

// Dispatcher fans committed changes out to subscribers.
type Dispatcher interface {
	Dispatch(ctx context.Context, rows []Captured, gens []Gen)
}

// CaptureDrainer is implemented by transactions that drain the capture buffer and commit in one round trip.
// A nil error means committed with rows, *DrainSkipped committed without rows, any other error not committed; the tx is finished in every case.
type CaptureDrainer interface {
	DrainCommit(ctx context.Context) ([]Captured, []Gen, error)
}

// SessionStmt is one statement to run under its own session.
type SessionStmt struct {
	Session Session
	SQL     string
	Args    []any
}

// SessionBatcher runs statements, each under its own session, in one round trip.
type SessionBatcher interface {
	QuerySessions(ctx context.Context, stmts []SessionStmt, timeout time.Duration) ([][]map[string]any, error)
}

// DrainSkipped means the drain failed outside constraint checking and was rolled back to a savepoint, so the tx can still commit.
type DrainSkipped struct{ Err error }

func (e *DrainSkipped) Error() string { return "realtime drain skipped: " + e.Err.Error() }
func (e *DrainSkipped) Unwrap() error { return e.Err }
