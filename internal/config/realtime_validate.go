package config

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/instancez/instancez/internal/domain"
)

const maxRealtimePayloadBytes = 16 << 20

var realtimeSizeRE = regexp.MustCompile(`(?i)^[0-9]+(\.[0-9]+)?(B|KB|MB|GB|TB)$`)

var realtimeExtensions = []string{"broadcast", "presence", "persistence"}

func validateTableRealtime(path string, r *domain.TableRealtime) domain.ValidationErrors {
	if r == nil {
		return nil
	}
	var errs domain.ValidationErrors
	for _, k := range r.UnknownKeys() {
		errs = append(errs, &domain.ValidationError{
			Path:       path + "." + k,
			Message:    fmt.Sprintf("unknown key %q", k),
			Suggestion: "Supported: old",
		})
	}
	if !slices.Contains([]string{"", "pk", "full"}, r.Old) {
		errs = append(errs, &domain.ValidationError{
			Path:       path + ".old",
			Message:    fmt.Sprintf("invalid value %q", r.Old),
			Suggestion: "Supported: pk, full",
		})
	}
	return errs
}

func validateRealtime(r *domain.Realtime) domain.ValidationErrors {
	if r == nil {
		return nil
	}
	var errs domain.ValidationErrors
	l := r.Limits
	for _, c := range []struct {
		key string
		val int
	}{
		{"messages_per_second", l.MessagesPerSecond},
		{"channels_per_connection", l.ChannelsPerConnection},
		{"max_changes_per_tx", l.MaxChangesPerTx},
		{"max_connections", l.MaxConnections},
	} {
		if c.val < 0 {
			errs = append(errs, &domain.ValidationError{
				Path:       "realtime.limits." + c.key,
				Message:    fmt.Sprintf("must be at least 1, got %d", c.val),
				Suggestion: "Remove the key to use the default",
			})
		}
	}
	if l.MaxPayload != "" {
		n := domain.ParseSizeBytes(l.MaxPayload)
		if !realtimeSizeRE.MatchString(l.MaxPayload) || n < 1 || n > maxRealtimePayloadBytes {
			errs = append(errs, &domain.ValidationError{
				Path:       "realtime.limits.max_payload",
				Message:    fmt.Sprintf("invalid size %q: must be between 1B and 16MB", l.MaxPayload),
				Suggestion: "Example: 3000KB",
			})
		}
	}
	for i, p := range r.Policies {
		errs = append(errs, validateRealtimePolicy(fmt.Sprintf("realtime.policies[%d]", i), p)...)
	}
	return errs
}

func validateRealtimePolicy(path string, p domain.RealtimePolicy) domain.ValidationErrors {
	var errs domain.ValidationErrors
	add := func(field, msg, fix string) {
		errs = append(errs, &domain.ValidationError{Path: path + "." + field, Message: msg, Suggestion: fix})
	}
	if len(p.Operations) == 0 {
		add("operations", "at least one operation is required", "Supported: select, insert")
	}
	var sel, ins bool
	for _, op := range p.Operations {
		switch op {
		case "select":
			sel = true
		case "insert":
			ins = true
		default:
			add("operations", fmt.Sprintf("invalid operation %q", op), "Supported: select, insert")
		}
	}
	for _, e := range p.Extensions {
		switch {
		case !slices.Contains(realtimeExtensions, e):
			add("extensions", fmt.Sprintf("invalid extension %q", e), "Supported: broadcast, presence, persistence")
		case e == "persistence" && (sel || !ins):
			add("extensions", "persistence is only valid on insert policies", "Move persistence to a policy with operations: [insert]")
		}
	}
	if !validRLSTypes[p.Type] {
		add("type", fmt.Sprintf("invalid policy type %q", p.Type), "Supported: permissive, restrictive")
	}
	if sel && p.Using == "" {
		add("using", "using is required for select", "")
	}
	if ins && p.WithCheck == "" {
		add("with_check", "with_check is required for insert", "")
	}
	if p.Using != "" && !sel {
		add("using", "using has no effect: only select reads it", "Remove using, or add select to operations")
	}
	if p.WithCheck != "" && !ins {
		add("with_check", "with_check has no effect: only insert reads it", "Remove with_check, or add insert to operations")
	}
	errs = append(errs, validateRLSExpr(path+".using", p.Using)...)
	errs = append(errs, validateRLSExpr(path+".with_check", p.WithCheck)...)
	return errs
}

func realtimeWarnings(r *domain.Realtime) domain.ValidationErrors {
	if r == nil {
		return nil
	}
	var ws domain.ValidationErrors
	for i, p := range r.Policies {
		for j := 0; j < i; j++ {
			if reflect.DeepEqual(normalizePolicy(r.Policies[j]), normalizePolicy(p)) {
				ws = append(ws, &domain.ValidationError{
					Path:       fmt.Sprintf("realtime.policies[%d]", i),
					Message:    fmt.Sprintf("duplicates realtime.policies[%d]", j),
					Suggestion: "Remove one of them",
				})
				break
			}
		}
	}
	return ws
}

func normalizePolicy(p domain.RealtimePolicy) domain.RealtimePolicy {
	p.Operations = slices.Sorted(slices.Values(p.Operations))
	if len(p.Extensions) == 0 {
		p.Extensions = []string{"broadcast", "presence"}
	}
	p.Extensions = slices.Sorted(slices.Values(p.Extensions))
	p.Using, p.WithCheck = strings.TrimSpace(p.Using), strings.TrimSpace(p.WithCheck)
	if p.Type == "" {
		p.Type = "permissive"
	}
	return p
}
