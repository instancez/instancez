package config

import (
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/instancez/instancez/internal/domain"
)

// identRE enforces safe SQL identifiers for all user-defined names (tables,
// columns, buckets, triggers, functions, args). Must start with a lowercase
// letter, then lowercase letters/digits/underscores, max 63 chars total.
var identRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

const identRule = "must start with a lowercase letter, followed by lowercase letters, digits, or underscores (max 63 chars)"

// reservedSQLKeywords contains Postgres keywords that cannot appear as a bare
// identifier in a DDL or query without double-quoting. We reject them at
// validate time because the migrator and PostgREST surface interpolate
// identifiers raw — e.g. `ALTER TABLE %s ADD COLUMN %s ...`. Sourced from
// the "reserved" and "reserved (can be function or type name)" rows of
// Postgres Appendix C: https://www.postgresql.org/docs/current/sql-keywords-appendix.html
//
// `users` is intentionally absent: it's the auth users table and is used as
// a bare identifier in our own migrations.
var reservedSQLKeywords = map[string]bool{
	"all": true, "analyse": true, "analyze": true, "and": true, "any": true,
	"array": true, "as": true, "asc": true, "asymmetric": true, "authorization": true,
	"binary": true, "both": true, "case": true, "cast": true, "check": true,
	"collate": true, "collation": true, "column": true, "concurrently": true,
	"constraint": true, "create": true, "cross": true, "current_catalog": true,
	"current_date": true, "current_role": true, "current_schema": true,
	"current_time": true, "current_timestamp": true, "current_user": true,
	"default": true, "deferrable": true, "desc": true, "distinct": true,
	"do": true, "else": true, "end": true, "except": true, "false": true,
	"fetch": true, "for": true, "foreign": true, "freeze": true, "from": true,
	"full": true, "grant": true, "group": true, "having": true, "ilike": true,
	"in": true, "initially": true, "inner": true, "intersect": true,
	"into": true, "is": true, "isnull": true, "join": true, "lateral": true,
	"leading": true, "left": true, "like": true, "limit": true,
	"localtime": true, "localtimestamp": true, "natural": true, "not": true,
	"notnull": true, "null": true, "offset": true, "on": true, "only": true,
	"or": true, "order": true, "outer": true, "overlaps": true, "placing": true,
	"primary": true, "references": true, "returning": true, "right": true,
	"select": true, "session_user": true, "similar": true, "some": true,
	"symmetric": true, "system_user": true, "table": true, "tablesample": true,
	"then": true, "to": true, "trailing": true, "true": true, "union": true,
	"unique": true, "user": true, "using": true, "variadic": true, "verbose": true,
	"when": true, "where": true, "window": true, "with": true,
}

func validateIdent(path, name string) *domain.ValidationError {
	if !identRE.MatchString(name) {
		return &domain.ValidationError{
			Path:    path,
			Message: fmt.Sprintf("invalid identifier %q: %s", name, identRule),
		}
	}
	if reservedSQLKeywords[name] {
		return &domain.ValidationError{
			Path:       path,
			Message:    fmt.Sprintf("%q is a reserved SQL keyword", name),
			Suggestion: "Pick a different name (e.g. add a prefix or suffix)",
		}
	}
	return nil
}

// dbFunctionTypeRE permits a conservative subset of Postgres type syntax:
// identifiers, whitespace, commas, dots, parentheses and brackets. This covers
// scalar types, schema-qualified names, "setof foo", and
// "table(id int, name text)". It deliberately excludes semicolons, quotes, and
// dollar signs so a malicious YAML can't inject CREATE/DROP statements through
// the returns or arg type fields.
var dbFunctionTypeRE = regexp.MustCompile(`^[a-zA-Z0-9_ ,.()\[\]]{1,256}$`)

// rpcReturnTypeRE is dbFunctionTypeRE without the length cap, since a table(...) return lists every column.
var rpcReturnTypeRE = regexp.MustCompile(`^[a-zA-Z0-9_ ,.()\[\]]+$`)

// rpcTypeTokenRE matches one Postgres type reference: an identifier, optionally
// schema-qualified, optionally parameterized with (n) and/or an array []
// suffix. Multiword types (see multiwordScalarTypes) are matched separately.
var rpcTypeTokenRE = regexp.MustCompile(`^[a-z_][a-z0-9_]*(\.[a-z_][a-z0-9_]*)?(\([0-9, ]*\))?(\[\])?$`)

// rpcColumnNameRE matches a table(...) column name.
var rpcColumnNameRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

const pgIdentOrUser = `(?:"\$user"|[a-z_][a-z0-9_]{0,62})`

var rpcTimeoutRE = regexp.MustCompile(`^[0-9]{1,10}(ms|s|min|h|d)?$`)

var (
	rpcTimeoutUnits = map[string]int64{"": 1, "ms": 1, "s": 1000, "min": 60_000, "h": 3_600_000, "d": 86_400_000}
	rpcMemUnits     = map[string]int64{"": 1, "kB": 1, "MB": 1 << 10, "GB": 1 << 20, "TB": 1 << 30}
)

// rpcSetRules allowlists rpc set: keys and their value ranges.
var rpcSetRules = map[string]struct {
	re    *regexp.Regexp
	hint  string
	units map[string]int64
	min   int64
}{
	"search_path":       {re: regexp.MustCompile(`^\s*$|^\s*` + pgIdentOrUser + `(?:\s*,\s*` + pgIdentOrUser + `)*\s*$`), hint: `Comma-separated lowercase schema names or "$user", or "" for an empty path`},
	"statement_timeout": {re: rpcTimeoutRE, hint: "0 to 2147483647 milliseconds, optionally with ms, s, min, h or d (at most 24d)", units: rpcTimeoutUnits},
	"lock_timeout":      {re: rpcTimeoutRE, hint: "0 to 2147483647 milliseconds, optionally with ms, s, min, h or d (at most 24d)", units: rpcTimeoutUnits},
	"work_mem":          {re: regexp.MustCompile(`^[0-9]{1,10}(kB|MB|GB|TB)?$`), hint: "64 to 2147483647 kB, optionally with kB, MB, GB or TB (under 2TB)", units: rpcMemUnits, min: 64},
}

// rpcSetInRange converts a regexp-checked value to base units and range-checks it.
func rpcSetInRange(v string, units map[string]int64, lo int64) bool {
	i := strings.IndexFunc(v, func(r rune) bool { return r < '0' || r > '9' })
	if i < 0 {
		i = len(v)
	}
	n, err := strconv.ParseInt(v[:i], 10, 64)
	if err != nil || n > math.MaxInt32 {
		return false
	}
	n *= units[v[i:]]
	return n >= lo && n <= math.MaxInt32
}

// multiwordScalarTypes are the standard multiword Postgres type names, which
// rpcTypeTokenRE (single-token) can't match. A migration (pg_dump, Supabase)
// can carry any of these, so they must validate as scalar return/arg types.
var multiwordScalarTypes = map[string]bool{
	"double precision":            true,
	"character varying":           true,
	"bit varying":                 true,
	"timestamp without time zone": true,
	"timestamp with time zone":    true,
	"time without time zone":      true,
	"time with time zone":         true,
}

// validPostgresTypes is a non-exhaustive allowlist of common Postgres type prefixes.
var validPostgresTypes = map[string]bool{
	"bigserial":   true,
	"serial":      true,
	"smallserial": true,
	"integer":     true,
	"bigint":      true,
	"smallint":    true,
	"int":         true,
	"text":        true,
	"varchar":     true,
	"char":        true,
	"boolean":     true,
	"bool":        true,
	"numeric":     true,
	"decimal":     true,
	"real":        true,
	"double":      true,
	"float":       true,
	"date":        true,
	"time":        true,
	"timetz":      true,
	"timestamp":   true,
	"timestamptz": true,
	"interval":    true,
	"uuid":        true,
	"jsonb":       true,
	"json":        true,
	"bytea":       true,
	"inet":        true,
	"cidr":        true,
	"macaddr":     true,
	"money":       true,
	"point":       true,
	"line":        true,
	"polygon":     true,
	"circle":      true,
	"box":         true,
	"tsquery":     true,
	"tsvector":    true,
	"xml":         true,
	"bit":         true,
}

var validOnDelete = map[string]bool{
	"cascade":  true,
	"restrict": true,
	"set_null": true,
}

var validRLSTypes = map[string]bool{
	"":            true, // default (permissive)
	"permissive":  true,
	"restrictive": true,
}

var validRLSOps = map[string]bool{
	"select": true,
	"insert": true,
	"update": true,
	"delete": true,
}

var validEmailProviders = map[string]bool{
	"resend": true, "ses": true,
}

// validEmailTemplateNames are the auth email kinds the backend actually
// sends; see defaultEmailTemplates in internal/adapter/http.
var validEmailTemplateNames = map[string]bool{
	"verification": true, "magiclink": true, "reset": true,
}

// rpcBodyDDLRE detects a pasted CREATE [OR REPLACE] FUNCTION statement at the
// start of an rpc body (allowing leading whitespace and -- comments). The
// migrator emits that wrapper itself, so bodies must be bare.
var rpcBodyDDLRE = regexp.MustCompile(`(?is)^\s*(--[^\n]*\n\s*)*create\s+(or\s+replace\s+)?function\b`)

// sqlBodyLead returns the first word of a language-sql body, or "(" for a
// parenthesized query, after whitespace, empty statements and comments (block
// comments nest, as in Postgres). It returns "" when no word follows or a block
// comment never closes, and the lowercased word after it as next.
func sqlBodyLead(body string) (lead, next string) {
	i, n := 0, len(body)
	for i < n {
		switch {
		case strings.IndexByte(" \t\n\r\f\v;", body[i]) >= 0:
			i++
		case strings.HasPrefix(body[i:], "--"):
			j := strings.IndexAny(body[i:], "\r\n")
			if j < 0 {
				return "", ""
			}
			i += j + 1
		case strings.HasPrefix(body[i:], "/*"):
			depth := 1
			i += 2
			for i < n && depth > 0 {
				switch {
				case strings.HasPrefix(body[i:], "/*"):
					depth++
					i += 2
				case strings.HasPrefix(body[i:], "*/"):
					depth--
					i += 2
				default:
					i++
				}
			}
			if depth > 0 {
				return "", ""
			}
		default:
			if body[i] == '(' {
				return "(", ""
			}
			word, rest := sqlWord(body[i:])
			if word == "" {
				return "", ""
			}
			next, _ = sqlBodyLead(rest)
			return word, next
		}
	}
	return "", ""
}

// sqlWord splits a leading ASCII word off s. A letter run followed by a digit, underscore or non-ASCII byte is an identifier, not a keyword.
func sqlWord(s string) (word, rest string) {
	i := 0
	for i < len(s) && s[i]|0x20 >= 'a' && s[i]|0x20 <= 'z' {
		i++
	}
	if i < len(s) && (s[i] == '_' || s[i] == '$' || s[i] >= '0' && s[i] <= '9' || s[i] >= 0x80) {
		return "", s
	}
	return strings.ToLower(s[:i]), s[i:]
}

// sqlBodyTxControl are the statements Postgres refuses inside a SQL function
// ("BEGIN is not allowed in an SQL function"). It accepts them at CREATE time and
// fails every call, so rejecting them early only removes a function that cannot run.
var sqlBodyTxControl = map[string]bool{"abort": true, "begin": true, "commit": true, "end": true, "rollback": true, "savepoint": true, "release": true, "start": true}

// sqlBodyCommands lists every Postgres command that may open a SQL function
// body, so a bare expression such as `coalesce(a, b)` still gets caught.
var sqlBodyCommands = map[string]bool{}

func init() {
	for _, c := range strings.Fields(`alter analyse analyze call checkpoint close cluster comment copy create deallocate
		declare delete discard do drop execute explain fetch grant import insert listen load lock merge move notify
		prepare reassign refresh reindex reset revoke security select set show table truncate unlisten update vacuum
		values with`) {
		sqlBodyCommands[c] = true
	}
}

// rlsCheckDDLRE detects a pasted CREATE ... statement where a boolean
// expression is expected.
var rlsCheckDDLRE = regexp.MustCompile(`(?is)^\s*create\b`)

var validStorageProviders = map[string]bool{
	"s3": true, "gcs": true, "local": true,
}

// idTokenOnlyProviders can sign in via signInWithIdToken without a client secret.
var idTokenOnlyProviders = map[string]bool{"google": true, "apple": true}

// allowedDefaults is the allowlist of SQL functions usable in field defaults.
var allowedDefaults = map[string]bool{
	"now()":        true,
	"uuid_v7()":    true,
	"uuid_v4()":    true,
	"current_date": true,
	"current_time": true,
}

// authDefaultTypes lists the column types each auth.* default can fill.
var authDefaultTypes = map[string]func(typ string) bool{
	"auth.uid()":   func(t string) bool { return t == "uuid" },
	"auth.role()":  isStringType,
	"auth.email()": isStringType,
	"auth.jwt()":   func(t string) bool { return t == "jsonb" || t == "json" },
}

// IsAllowedDefault reports whether expr is an exact allowlisted default expression.
func IsAllowedDefault(expr string) bool {
	return allowedDefaults[expr] || authDefaultTypes[expr] != nil
}

// reservedTableNames cannot be used by user-defined tables.
var reservedTableNames = map[string]bool{}

// Validate checks a Config for all errors and returns them as a collected list.
func Validate(cfg *domain.Config) domain.ValidationErrors { return validate(cfg, false) }

// ValidateLocal is Validate for `inz dev` and `inz validate`: a provider secret
// that is not set yet is not an error.
func ValidateLocal(cfg *domain.Config) domain.ValidationErrors { return validate(cfg, true) }

func validate(cfg *domain.Config, local bool) domain.ValidationErrors {
	var errs domain.ValidationErrors

	// Unknown keys detected at decode time are reported first, alongside the
	// structural errors below, so the caller sees everything in one pass.
	errs = append(errs, cfg.UnknownKeys...)
	errs = append(errs, cfg.ExpandErrors...)

	if cfg.Version != 1 {
		errs = append(errs, &domain.ValidationError{
			Path:       "version",
			Message:    fmt.Sprintf("unsupported version %d (expected 1)", cfg.Version),
			Suggestion: "Set version: 1",
		})
	}

	errs = append(errs, validateProviders(&cfg.Providers)...)
	errs = append(errs, validateAuth(cfg.Auth, local)...)
	errs = append(errs, validateTables(cfg.Tables, cfg.Auth)...)
	errs = append(errs, validateRealtime(cfg.Realtime)...)
	errs = append(errs, validateStorage(cfg.Storage)...)
	errs = append(errs, validateRPC(cfg.RPC)...)
	errs = append(errs, validateCodeFunctions(cfg.Functions)...)

	// Cross-cutting: FK reference validation
	fkErrs, _ := checkForeignKeys(cfg.Tables, cfg.Auth)
	errs = append(errs, fkErrs...)

	// Cross-cutting: declared features must have the providers that back them
	errs = append(errs, validateProviderRequirements(cfg)...)

	errs = dedupeErrors(errs)
	if len(errs) == 0 {
		return nil
	}
	return errs
}

// dedupeErrors drops later errors with the same path and message.
func dedupeErrors(errs domain.ValidationErrors) domain.ValidationErrors {
	type key struct{ path, msg string }
	seen := make(map[key]bool, len(errs))
	out := errs[:0]
	for _, e := range errs {
		k := key{e.Path, e.Message}
		if !seen[k] {
			seen[k] = true
			out = append(out, e)
		}
	}
	return out
}

// LogWarnings logs every config warning at warn level.
func LogWarnings(logger *slog.Logger, cfg *domain.Config) {
	for _, w := range Warnings(cfg) {
		logger.Warn("config warning", "path", w.Path, "message", w.Message)
	}
}

// LocalWarnings reports what local validation relaxes but inz serve still rejects.
func LocalWarnings(cfg *domain.Config) domain.ValidationErrors {
	if cfg == nil || cfg.Auth == nil {
		return nil
	}
	var ws domain.ValidationErrors
	for _, name := range slices.Sorted(maps.Keys(cfg.Auth.OAuth)) {
		if p := cfg.Auth.OAuth[name]; p != nil && p.ClientSecret == "" && !idTokenOnlyProviders[name] {
			ws = append(ws, &domain.ValidationError{
				Path:       "auth.oauth." + name + ".client_secret",
				Message:    "empty: inz serve rejects this (required)",
				Suggestion: "Set the env var it references, or add it to .development.env",
			})
		}
	}
	return ws
}

// Warnings reports config that is valid but probably not what the author meant; it never blocks a deploy.
func Warnings(cfg *domain.Config) domain.ValidationErrors {
	var ws domain.ValidationErrors
	for _, name := range slices.Sorted(maps.Keys(cfg.Tables)) {
		t := cfg.Tables[name]
		path := "tables." + name + ".rls_enabled"
		switch {
		case t.RLSEnabled == nil && len(t.RLS) > 0:
			ws = append(ws, &domain.ValidationError{
				Path:       path,
				Message:    "not set, inferred as true because the table has rls policies; removing the last policy would turn RLS off",
				Suggestion: "Add rls_enabled: true",
			})
		case t.RLSEnabled == nil:
			ws = append(ws, &domain.ValidationError{
				Path:       path,
				Message:    "not set, inferred as false (RLS is off): anon and authenticated clients can read and write every row",
				Suggestion: "Add rls_enabled: true (deny by default) or rls_enabled: false (public table)",
			})
		case !*t.RLSEnabled:
			ws = append(ws, &domain.ValidationError{
				Path:       path,
				Message:    "RLS is disabled: anon and authenticated clients can read and write every row",
				Suggestion: "Set rls_enabled: true and add policies, unless this table is meant to be public",
			})
		}
	}
	ws = append(ws, realtimeWarnings(cfg.Realtime)...)
	ws = append(ws, compositePKFKWarnings(cfg.Tables)...)
	_, fkWarns := checkForeignKeys(cfg.Tables, cfg.Auth)
	ws = append(ws, fkWarns...)
	ws = append(ws, fieldRefWarnings(cfg.Tables)...)
	if cfg.Auth != nil {
		for _, name := range slices.Sorted(maps.Keys(idTokenOnlyProviders)) {
			if p := cfg.Auth.OAuth[name]; p != nil && p.ClientSecret == "" {
				ws = append(ws, &domain.ValidationError{
					Path:       "auth.oauth." + name + ".client_secret",
					Message:    "empty: only signInWithIdToken works, the redirect sign-in flow needs a secret",
					Suggestion: "Set client_secret if you use signInWithOAuth",
				})
			}
		}
		if p := cfg.Auth.OAuth["apple"]; p != nil {
			if w := appleSecretWarning(p.ClientSecret); w != nil {
				ws = append(ws, w)
			}
		}
	}
	if cfg.Server.MaxLimit == 100 {
		ws = append(ws, &domain.ValidationError{
			Path:       "server.max_limit",
			Message:    "100 was the old unenforced default and now caps every read at 100 rows",
			Suggestion: "Remove max_limit to use the 1000 default, or set the cap you want (-1 disables it)",
		})
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.RPC)) {
		fn := cfg.RPC[name]
		if _, pinned := fn.Set["search_path"]; strings.EqualFold(fn.Security, "definer") && !pinned {
			ws = append(ws, &domain.ValidationError{
				Path:       "rpc." + name + ".set.search_path",
				Message:    "security: definer without a pinned search_path lets callers shadow the objects the body uses",
				Suggestion: `Add set: { search_path: "" } and schema-qualify names, or list the schemas the body needs`,
			})
		}
	}
	return ws
}

func validateProviders(p *domain.Providers) domain.ValidationErrors {
	var errs domain.ValidationErrors

	if p.Email != nil {
		if !validEmailProviders[p.Email.Type] {
			errs = append(errs, &domain.ValidationError{
				Path:       "providers.email.type",
				Message:    fmt.Sprintf("unknown email provider type %q", p.Email.Type),
				Suggestion: "Supported types: resend, ses",
			})
		} else if p.Email.APIKey == "" {
			errs = append(errs, &domain.ValidationError{
				Path:       "providers.email.api_key",
				Message:    "required",
				Suggestion: "Set the env var referenced here or add it to your .env file",
			})
		}
	}

	if p.Storage != nil {
		if !validStorageProviders[p.Storage.Type] {
			errs = append(errs, &domain.ValidationError{
				Path:       "providers.storage.type",
				Message:    fmt.Sprintf("unknown storage provider type %q", p.Storage.Type),
				Suggestion: "Supported types: s3, gcs, local",
			})
		} else if p.Storage.Type == "s3" && p.Storage.Bucket == "" {
			errs = append(errs, &domain.ValidationError{
				Path:       "providers.storage.bucket",
				Message:    "required for s3 provider",
				Suggestion: "Set INSTANCEZ_S3_BUCKET in your environment or .env file",
			})
		} else if p.Storage.Type == "gcs" && p.Storage.Bucket == "" {
			errs = append(errs, &domain.ValidationError{
				Path:       "providers.storage.bucket",
				Message:    "required for gcs provider",
				Suggestion: "Set providers.storage.bucket to your GCS bucket name",
			})
		}
	}

	return errs
}

// validateProviderRequirements enforces cross-cutting dependencies between
// declared features and the providers that back them: storage buckets need a
// storage provider, and email-verified auth needs an email provider. Running
// this in Validate means dev, serve, and `validate` all reject the same
// misconfig instead of only serve catching it at boot.
func validateProviderRequirements(cfg *domain.Config) domain.ValidationErrors {
	var errs domain.ValidationErrors

	if len(cfg.Storage) > 0 && cfg.Providers.Storage == nil {
		errs = append(errs, &domain.ValidationError{
			Path:       "providers.storage",
			Message:    "storage buckets are configured but no storage provider is set",
			Suggestion: "Add a providers.storage block (type: s3, gcs or local)",
		})
	}

	if cfg.Auth != nil && cfg.Auth.Email != nil && cfg.Auth.Email.VerifyEmail && cfg.Providers.Email == nil {
		errs = append(errs, &domain.ValidationError{
			Path:       "providers.email",
			Message:    "auth.email.verify_email is true but no email provider is set",
			Suggestion: "Add a providers.email block (type: resend), or set auth.email.verify_email: false",
		})
	}

	return errs
}

func validateAuth(auth *domain.Auth, local bool) domain.ValidationErrors {
	if auth == nil {
		return nil
	}
	var errs domain.ValidationErrors

	// Validate email templates
	if auth.Email != nil {
		for name, tmpl := range auth.Email.Templates {
			path := fmt.Sprintf("auth.email.templates.%s", name)
			if !validEmailTemplateNames[name] {
				errs = append(errs, &domain.ValidationError{
					Path:       path,
					Message:    fmt.Sprintf("unknown email template %q", name),
					Suggestion: "Supported templates: verification, magiclink, reset",
				})
				continue
			}
			if tmpl.Subject == "" {
				errs = append(errs, &domain.ValidationError{
					Path:    path + ".subject",
					Message: "subject is required",
				})
			}
			if tmpl.Body == "" && tmpl.BodyFile == "" {
				errs = append(errs, &domain.ValidationError{
					Path:    path,
					Message: "either body or body_file is required",
				})
			}
			if tmpl.Body != "" && tmpl.BodyFile != "" {
				errs = append(errs, &domain.ValidationError{
					Path:    path,
					Message: "specify body or body_file, not both",
				})
			}
		}
	}

	// Validate OAuth providers
	for name, p := range auth.OAuth {
		if p == nil {
			continue
		}
		if p.ClientID == "" {
			errs = append(errs, &domain.ValidationError{Path: "auth.oauth." + name + ".client_id", Message: "required"})
		}
		if p.ClientSecret == "" && !local && !idTokenOnlyProviders[name] {
			errs = append(errs, &domain.ValidationError{Path: "auth.oauth." + name + ".client_secret", Message: "required"})
		}
		if name == "apple" {
			if e := validateAppleSecret(p.ClientSecret); e != nil {
				errs = append(errs, e)
			}
		}
		// redirect_url is optional: when blank the auth handler fills it with
		// this server's own callback URL (AuthHandler.effectiveOAuthConfig).
		// Whatever value ends up in use still has to be registered with the
		// provider's OAuth app/console.
	}

	return errs
}

func validateAppleSecret(secret string) *domain.ValidationError {
	const path = "auth.oauth.apple.client_secret"
	if secret == "" || secret == unresolvedEnvPlaceholder || strings.Contains(secret, "${") {
		return nil
	}
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(secret, claims); err != nil {
		return &domain.ValidationError{Path: path, Message: "must be a JWT signed with your Apple .p8 key"}
	}
	return nil
}

// appleSecretWarning flags an expired or soon-to-expire Apple secret; an expired one must not block boot.
func appleSecretWarning(secret string) *domain.ValidationError {
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(secret, claims); err != nil {
		return nil
	}
	exp, err := claims.GetExpirationTime()
	if err != nil || exp == nil {
		return nil
	}
	path := "auth.oauth.apple.client_secret"
	switch left := time.Until(exp.Time); {
	case left < 0:
		return &domain.ValidationError{Path: path, Message: "expired; Apple sign-in fails with invalid_client until you generate a new secret", Suggestion: "Apple secrets last 6 months at most"}
	case left < 30*24*time.Hour:
		return &domain.ValidationError{Path: path, Message: "expires within 30 days; Apple sign-in will fail after that", Suggestion: "Generate a new secret before it expires"}
	}
	return nil
}

func isTimestampType(t string) bool {
	t = strings.ToLower(t)
	if i := strings.IndexByte(t, '('); i >= 0 {
		t = t[:i]
	}
	switch strings.Join(strings.Fields(t), " ") {
	case "timestamp", "timestamptz", "timestamp with time zone", "timestamp without time zone":
		return true
	}
	return false
}

func validateTables(tables map[string]domain.Table, auth *domain.Auth) domain.ValidationErrors {
	var errs domain.ValidationErrors
	resolve := domain.ResolverOver(tables)

	for name, table := range tables {
		path := fmt.Sprintf("tables.%s", name)

		if err := validateIdent(path, name); err != nil {
			errs = append(errs, err)
		}

		// renamed_from is interpolated into ALTER TABLE ... RENAME, so it has to
		// clear the same identifier check as the name it replaces.
		if table.RenamedFrom != "" {
			if err := validateIdent(path+".renamed_from", table.RenamedFrom); err != nil {
				errs = append(errs, err)
			}
		}

		if table.Schema != "" {
			if err := validateIdent(path+".schema", table.Schema); err != nil {
				errs = append(errs, err)
			}
			// auth, storage and realtime schemas are owned by the framework.
			if table.Schema == "auth" || table.Schema == "storage" || table.Schema == "realtime" {
				errs = append(errs, &domain.ValidationError{
					Path:       fmt.Sprintf("tables.%s.schema", name),
					Message:    fmt.Sprintf("schema %q is reserved by the framework", table.Schema),
					Suggestion: "Use a different schema or omit it to default to public.",
				})
				continue
			}
		}

		errs = append(errs, validateTableRealtime(path+".realtime", table.Realtime)...)

		// Reserved name check
		if reservedTableNames[name] {
			errs = append(errs, &domain.ValidationError{
				Path:       path,
				Message:    fmt.Sprintf("%q is reserved for auth", name),
				Suggestion: "Use a different table name",
			})
		}

		// Must have at least one field (users table may have zero custom fields
		// since core columns are auto-generated by migrations)
		if len(table.Fields) == 0 && (name != "users" || auth == nil) {
			errs = append(errs, &domain.ValidationError{
				Path:    path,
				Message: "table must have at least one field",
			})
			continue
		}

		// Validate fields
		hasPK := false
		seenFields := map[string]int{}
		for i, field := range table.Fields {
			fpath := fmt.Sprintf("%s.fields.%s", path, field.Name)
			if field.Name != "" {
				if first, dup := seenFields[field.Name]; dup {
					errs = append(errs, &domain.ValidationError{
						Path:       fmt.Sprintf("%s.fields[%d]", path, i),
						Message:    fmt.Sprintf("duplicate field %q (first at fields[%d])", field.Name, first),
						Suggestion: "Remove or rename one of them",
					})
				} else {
					seenFields[field.Name] = i
				}
			}

			if err := validateIdent(fpath, field.Name); err != nil {
				errs = append(errs, err)
			}

			if field.RenamedFrom != "" {
				if err := validateIdent(fpath+".renamed_from", field.RenamedFrom); err != nil {
					errs = append(errs, err)
				}
			}

			if field.PrimaryKey {
				hasPK = true
			}

			if field.AutoUpdatedAt && !isTimestampType(field.Type) {
				errs = append(errs, &domain.ValidationError{
					Path:       fpath + ".auto_updated_at",
					Message:    "auto_updated_at requires a timestamp or timestamptz field",
					Suggestion: "Change the type to timestamptz",
				})
			}

			if field.AutoUpdatedAt && field.Immutable {
				errs = append(errs, &domain.ValidationError{
					Path:       fpath + ".immutable",
					Message:    "a field cannot be both auto_updated_at and immutable",
					Suggestion: "Remove one of the two options",
				})
			}

			// FK fields infer type — others must declare it
			if field.ForeignKey == nil && field.Type == "" {
				errs = append(errs, &domain.ValidationError{
					Path:    fpath,
					Message: "type is required (or use foreign_key to infer type)",
				})
			}
			if field.Type != "" {
				errs = append(errs, validateFieldType(fpath, field.Type)...)
			}

			// Validate default values
			if field.Default != nil {
				errs = append(errs, validateDefault(fpath, field.Default, domain.EffectiveType(field, resolve))...)
			}

			// FK validation (structural — cross-ref checked separately)
			if field.ForeignKey != nil {
				fkPath := fpath + ".foreign_key"
				if field.ForeignKey.References == "" {
					errs = append(errs, &domain.ValidationError{
						Path:    fkPath + ".references",
						Message: "references is required",
					})
				} else if _, _, _, perr := domain.ParseFKReference(field.ForeignKey.References); perr != nil {
					errs = append(errs, &domain.ValidationError{
						Path:       fkPath + ".references",
						Message:    fmt.Sprintf("invalid reference %q", field.ForeignKey.References),
						Suggestion: "Use format: table.column or schema.table.column",
					})
				}
				if field.ForeignKey.OnDelete != "" && !validOnDelete[field.ForeignKey.OnDelete] {
					errs = append(errs, &domain.ValidationError{
						Path:       fkPath + ".on_delete",
						Message:    fmt.Sprintf("invalid on_delete %q", field.ForeignKey.OnDelete),
						Suggestion: "Supported: cascade, restrict, set_null",
					})
				}
			}

			for _, bound := range []struct {
				name string
				set  bool
			}{{"min", field.Min != nil}, {"max", field.Max != nil}} {
				if bound.set && field.Type != "" && !isNumericType(field.Type) {
					errs = append(errs, &domain.ValidationError{
						Path:       fpath + "." + bound.name,
						Message:    fmt.Sprintf("%s is only supported on numeric types, not %s", bound.name, field.Type),
						Suggestion: "Use check, e.g. check: \"char_length(" + field.Name + ") <= 280\"",
					})
				}
			}

			// Validate enum
			if len(field.Enum) > 0 && field.Type != "" && !isStringType(field.Type) {
				errs = append(errs, &domain.ValidationError{
					Path:    fpath + ".enum",
					Message: "enum is only supported on text/varchar types",
				})
			}
		}

		isAuthUsers := name == "users" && auth != nil
		if !hasPK && !isAuthUsers {
			errs = append(errs, &domain.ValidationError{
				Path:       path,
				Message:    "table must have a primary key",
				Suggestion: "Add primary_key: true to one of the fields",
			})
		}

		// Validate indexes
		for i, idx := range table.Indexes {
			idxPath := fmt.Sprintf("%s.indexes[%d]", path, i)
			if len(idx.Columns) == 0 {
				errs = append(errs, &domain.ValidationError{
					Path:    idxPath,
					Message: "index must have at least one column",
				})
			}
			if !slices.Contains(domain.IndexMethods, idx.EffectiveMethod()) {
				errs = append(errs, &domain.ValidationError{
					Path:       idxPath + ".method",
					Message:    fmt.Sprintf("invalid index method %q", idx.Method),
					Suggestion: "Supported: " + strings.Join(domain.IndexMethods, ", "),
				})
			} else if idx.Unique && idx.EffectiveMethod() != "btree" {
				errs = append(errs, &domain.ValidationError{
					Path:    idxPath + ".method",
					Message: "unique indexes only support the btree method",
				})
			}
			if idx.EffectiveMethod() == "hash" && len(idx.Columns) > 1 {
				errs = append(errs, &domain.ValidationError{
					Path:    idxPath + ".method",
					Message: "hash indexes support a single column",
				})
			}
			for _, col := range idx.Columns {
				if _, ok := table.GetField(col); !ok {
					errs = append(errs, &domain.ValidationError{
						Path:       idxPath,
						Message:    fmt.Sprintf("column %q not found in table fields", col),
						Suggestion: fmt.Sprintf("Add %q to the fields section or check spelling", col),
					})
				}
			}
		}

		if table.RLSEnabled != nil && !*table.RLSEnabled && len(table.RLS) > 0 {
			errs = append(errs, &domain.ValidationError{
				Path:       path + ".rls_enabled",
				Message:    "rls_enabled is false but the table declares rls policies, which would never apply",
				Suggestion: "Set rls_enabled: true, or remove the rls policies",
			})
		}

		// Validate RLS
		errs = append(errs, validateRLS(path, table.RLS)...)
	}

	return errs
}

func validateRLS(parentPath string, policies []domain.RLSPolicy) domain.ValidationErrors {
	var errs domain.ValidationErrors
	for i, p := range policies {
		ppath := fmt.Sprintf("%s.rls[%d]", parentPath, i)
		if len(p.Operations) == 0 {
			errs = append(errs, &domain.ValidationError{
				Path:    ppath + ".operations",
				Message: "at least one operation is required",
			})
		}

		var hasSelectOrDelete, hasInsert, hasUpdate bool
		for _, op := range p.Operations {
			if !validRLSOps[op] {
				errs = append(errs, &domain.ValidationError{
					Path:       ppath + ".operations",
					Message:    fmt.Sprintf("invalid operation %q", op),
					Suggestion: "Supported: select, insert, update, delete",
				})
				continue
			}
			switch op {
			case "select", "delete":
				hasSelectOrDelete = true
			case "insert":
				hasInsert = true
			case "update":
				hasUpdate = true
			}
		}

		if !validRLSTypes[p.Type] {
			errs = append(errs, &domain.ValidationError{
				Path:       ppath + ".type",
				Message:    fmt.Sprintf("invalid policy type %q", p.Type),
				Suggestion: "Supported: permissive, restrictive",
			})
		}

		needsUsing := hasSelectOrDelete || hasUpdate
		needsWithCheck := hasInsert || hasUpdate
		hasUsing := p.Using != ""
		hasWithCheck := p.WithCheck != ""

		// Postgres auto-fills the missing clause from the other one for an
		// UPDATE policy, but the two directions are NOT symmetric:
		//
		//   - using-only: Postgres reuses `using` as `with_check` too,
		//     checked against the new row. This holds for both permissive
		//     and restrictive policies.
		//   - with_check-only: Postgres does NOT fall back to `with_check`
		//     (or default to `true`) for the missing `using`. For a
		//     restrictive policy this is harmless: a missing `using` there
		//     is a no-op, since restrictive policies AND together and add
		//     no visibility grant of their own. For a permissive policy
		//     (including the default empty type), a missing `using` makes
		//     the policy grant zero row visibility for update, so no row is
		//     ever updatable through it regardless of `with_check`. Verified
		//     empirically against Postgres 16, not just documented
		//     behavior. So the with_check-only auto-fill only counts as
		//     satisfying `using` for restrictive policies.
		usingSatisfiedByAutoFill := hasUpdate && !hasSelectOrDelete && hasWithCheck && p.Type == "restrictive"
		withCheckSatisfiedByAutoFill := hasUpdate && !hasInsert && hasUsing

		errs = append(errs, validateRLSExpr(ppath+".using", p.Using)...)
		errs = append(errs, validateRLSExpr(ppath+".with_check", p.WithCheck)...)

		if hasUsing && !needsUsing {
			errs = append(errs, &domain.ValidationError{
				Path:       ppath + ".using",
				Message:    "using has no effect: none of the listed operations read it (select, update, delete)",
				Suggestion: "Remove using, or add select/update/delete to operations",
			})
		}
		if hasWithCheck && !needsWithCheck {
			errs = append(errs, &domain.ValidationError{
				Path:       ppath + ".with_check",
				Message:    "with_check has no effect: none of the listed operations read it (insert, update)",
				Suggestion: "Remove with_check, or add insert/update to operations",
			})
		}
		if needsUsing && !hasUsing && !usingSatisfiedByAutoFill {
			errs = append(errs, &domain.ValidationError{
				Path:    ppath + ".using",
				Message: "using is required: select, delete, or update reads it and has no fallback",
			})
		}
		if needsWithCheck && !hasWithCheck && !withCheckSatisfiedByAutoFill {
			errs = append(errs, &domain.ValidationError{
				Path:    ppath + ".with_check",
				Message: "with_check is required: insert or update reads it and has no fallback",
			})
		}
	}
	return errs
}

// validateRLSExpr applies the DDL-injection guards (bare `;`, pasted CREATE
// statements) that used to run once against the shared `check` field, now
// run independently against `using` and `with_check`.
func validateRLSExpr(path, expr string) domain.ValidationErrors {
	var errs domain.ValidationErrors
	switch {
	case expr == "":
		// Emptiness is a required/not-applicable concern, handled by the caller.
	case strings.Contains(expr, ";"):
		errs = append(errs, &domain.ValidationError{
			Path:       path,
			Message:    "must be a single boolean expression without `;` — it is inserted into the generated CREATE POLICY statement",
			Suggestion: "Example: user_id = auth.uid()",
		})
	case rlsCheckDDLRE.MatchString(expr):
		errs = append(errs, &domain.ValidationError{
			Path:       path,
			Message:    "must be a boolean expression, not a CREATE statement — instancez generates the policy DDL for you",
			Suggestion: "Keep only the expression, e.g. user_id = auth.uid()",
		})
	default:
		if r := checkSQLExpr(expr); r != "" {
			errs = append(errs, &domain.ValidationError{
				Path:       path,
				Message:    "invalid SQL expression: " + r,
				Suggestion: "Example: user_id = auth.uid()",
			})
		}
	}
	return errs
}

var bucketNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

const bucketNameRule = "must start with a lowercase letter or digit, followed by lowercase letters, digits, hyphens or underscores (max 63 chars)"

// reservedBucketNames are /storage/v1/object/<segment> routes that would shadow a bucket of the same name.
var reservedBucketNames = map[string]bool{
	"public": true, "sign": true, "authenticated": true, "info": true,
	"upload": true, "list": true, "move": true, "copy": true,
}

func validateStorage(storage map[string]domain.Bucket) domain.ValidationErrors {
	var errs domain.ValidationErrors
	for name, bucket := range storage {
		path := fmt.Sprintf("storage.%s", name)

		if !bucketNameRE.MatchString(name) {
			errs = append(errs, &domain.ValidationError{
				Path:       path,
				Message:    fmt.Sprintf("invalid bucket name %q: %s", name, bucketNameRule),
				Suggestion: "Use lowercase letters, digits, hyphens or underscores, e.g. brand-logos",
			})
		} else if reservedSQLKeywords[name] {
			errs = append(errs, &domain.ValidationError{
				Path:       path,
				Message:    fmt.Sprintf("%q is a reserved SQL keyword", name),
				Suggestion: "Pick a different name (e.g. add a prefix or suffix)",
			})
		} else if reservedBucketNames[name] {
			errs = append(errs, &domain.ValidationError{
				Path:       path,
				Message:    fmt.Sprintf("bucket name %q is reserved: /storage/v1/object/%s/... is a storage route", name, name),
				Suggestion: "Pick a different bucket name (e.g. add a prefix or suffix)",
			})
		}
		if name == "v1" {
			errs = append(errs, &domain.ValidationError{
				Path:       path,
				Message:    `bucket name "v1" is reserved: /storage/v1 is the Supabase-compatible namespace`,
				Suggestion: "Pick a different bucket name",
			})
		}

		errs = append(errs, validateRLS(path, bucket.RLS)...)

		if bucket.MaxSize != "" {
			if !isValidSize(bucket.MaxSize) {
				errs = append(errs, &domain.ValidationError{
					Path:       path + ".max_size",
					Message:    fmt.Sprintf("invalid size %q", bucket.MaxSize),
					Suggestion: "Use format like 2MB, 50MB, 1GB",
				})
			}
		}
	}
	return errs
}

func validateRPC(functions map[string]domain.Function) domain.ValidationErrors {
	var errs domain.ValidationErrors
	for name, fn := range functions {
		path := fmt.Sprintf("rpc.%s", name)
		errs = append(errs, validateRPCFunction(path, name, fn)...)
	}
	return errs
}

var validRPCLanguages = map[string]bool{
	"sql":     true,
	"plpgsql": true,
}

var validRPCVolatility = map[string]bool{
	"volatile":  true,
	"stable":    true,
	"immutable": true,
}

var validRPCSecurity = map[string]bool{
	"invoker": true,
	"definer": true,
}

func validateRPCFunction(path, name string, fn domain.Function) domain.ValidationErrors {
	var errs domain.ValidationErrors

	if err := validateIdent(path, name); err != nil {
		errs = append(errs, err)
		return errs
	}

	if fn.Body == "" {
		errs = append(errs, &domain.ValidationError{
			Path:    path + ".body",
			Message: "body is required",
		})
	}
	if strings.Contains(fn.Body, "$ub$") {
		errs = append(errs, &domain.ValidationError{
			Path:       path + ".body",
			Message:    "body must not contain the reserved dollar-quote tag $ub$",
			Suggestion: "Rename any local dollar-quoted literals",
		})
	}
	if rpcBodyDDLRE.MatchString(fn.Body) {
		errs = append(errs, &domain.ValidationError{
			Path:       path + ".body",
			Message:    "body must be the bare function body — instancez wraps it in CREATE OR REPLACE FUNCTION for you",
			Suggestion: "Remove the CREATE OR REPLACE FUNCTION ... AS $$ wrapper and keep only the body between the dollar quotes",
		})
	}

	if strings.EqualFold(fn.Language, "sql") && fn.Body != "" {
		lead, next := sqlBodyLead(fn.Body)
		switch {
		case sqlBodyTxControl[lead] || lead == "prepare" && next == "transaction":
			stmt := strings.ToUpper(lead)
			if lead == "prepare" {
				stmt += " TRANSACTION"
			}
			errs = append(errs, &domain.ValidationError{
				Path:       path + ".body",
				Message:    stmt + " is not allowed in a language sql body",
				Suggestion: "Use language plpgsql for BEGIN ... END blocks; transaction control is not allowed inside functions",
			})
		case lead != "(" && !sqlBodyCommands[lead]:
			errs = append(errs, &domain.ValidationError{
				Path:       path + ".body",
				Message:    "language sql body must start with a SQL command (SELECT, WITH, INSERT, UPDATE, DELETE, VALUES, CALL, ...)",
				Suggestion: "Prefix the expression with SELECT, or use language plpgsql with BEGIN ... END",
			})
		}
	}

	if e := validateRPCReturnType(path+".returns.type", fn.Returns.Type); e != nil {
		errs = append(errs, e)
	}

	if !validRPCLanguages[strings.ToLower(fn.Language)] {
		errs = append(errs, &domain.ValidationError{
			Path:       path + ".language",
			Message:    fmt.Sprintf("unsupported language %q", fn.Language),
			Suggestion: "Supported: sql, plpgsql",
		})
	}
	if !validRPCVolatility[strings.ToLower(fn.Volatility)] {
		errs = append(errs, &domain.ValidationError{
			Path:       path + ".volatility",
			Message:    fmt.Sprintf("invalid volatility %q", fn.Volatility),
			Suggestion: "Supported: volatile, stable, immutable",
		})
	}
	if !validRPCSecurity[strings.ToLower(fn.Security)] {
		errs = append(errs, &domain.ValidationError{
			Path:       path + ".security",
			Message:    fmt.Sprintf("invalid security %q", fn.Security),
			Suggestion: "Supported: invoker (default), definer",
		})
	}

	seenArgs := make(map[string]bool, len(fn.Args))
	for i, arg := range fn.Args {
		argPath := fmt.Sprintf("%s.args[%d]", path, i)
		if err := validateIdent(argPath+".name", arg.Name); err != nil {
			errs = append(errs, err)
			continue
		}
		if seenArgs[arg.Name] {
			errs = append(errs, &domain.ValidationError{
				Path:    argPath + ".name",
				Message: fmt.Sprintf("duplicate arg name %q", arg.Name),
			})
		}
		seenArgs[arg.Name] = true
		if arg.Type == "" {
			errs = append(errs, &domain.ValidationError{
				Path:    argPath + ".type",
				Message: "type is required",
			})
		} else if !dbFunctionTypeRE.MatchString(arg.Type) {
			errs = append(errs, &domain.ValidationError{
				Path:    argPath + ".type",
				Message: fmt.Sprintf("invalid type %q", arg.Type),
			})
		}
	}
	for _, k := range slices.Sorted(maps.Keys(fn.Set)) {
		rule, ok := rpcSetRules[k]
		switch {
		case !ok:
			errs = append(errs, &domain.ValidationError{Path: path + ".set." + k, Message: fmt.Sprintf("unsupported setting %q", k),
				Suggestion: "Supported: lock_timeout, search_path, statement_timeout, work_mem"})
		case !rule.re.MatchString(fn.Set[k]) || (rule.units != nil && !rpcSetInRange(fn.Set[k], rule.units, rule.min)):
			errs = append(errs, &domain.ValidationError{Path: path + ".set." + k, Message: fmt.Sprintf("invalid %s %q", k, fn.Set[k]), Suggestion: rule.hint})
		}
	}
	return errs
}

// validateRPCReturnType checks a returns.type against the recognized return
// kinds: void, record, a scalar/composite type, setof <type>, or table(...).
// It stays a permissive superset so Supabase-migrated functions import cleanly;
// it only rejects an empty value, charset-unsafe input, and a setof or
// table(...) with a missing or malformed payload.
func validateRPCReturnType(path, raw string) *domain.ValidationError {
	t := strings.TrimSpace(raw)
	if t == "" {
		return &domain.ValidationError{
			Path:    path,
			Message: "returns.type is required (use \"void\" for no return value)",
		}
	}
	if !rpcReturnTypeRE.MatchString(t) {
		return &domain.ValidationError{
			Path:    path,
			Message: fmt.Sprintf("invalid return type %q", raw),
		}
	}

	// void, record, and plain scalar/composite names all fall through to the
	// default identifier check.
	lower := strings.ToLower(t)
	switch {
	case lower == "setof" || strings.HasPrefix(lower, "setof "):
		target := strings.TrimSpace(t[len("setof"):])
		if !isRPCTypeToken(target) {
			return &domain.ValidationError{
				Path:       path,
				Message:    fmt.Sprintf("setof requires a table or type name, got %q", raw),
				Suggestion: "e.g. setof todos",
			}
		}
		return nil
	case strings.HasPrefix(lower, "table(") || strings.HasPrefix(lower, "table ("):
		return validateRPCTableReturn(path, t, raw)
	default:
		if !isRPCTypeToken(t) {
			return &domain.ValidationError{
				Path:    path,
				Message: fmt.Sprintf("invalid return type %q", raw),
			}
		}
		return nil
	}
}

// validateRPCTableReturn checks a table(col type, ...) return type has a
// balanced, non-empty column list where every column carries a name and a type.
func validateRPCTableReturn(path, t, raw string) *domain.ValidationError {
	invalid := &domain.ValidationError{
		Path:       path,
		Message:    fmt.Sprintf("invalid table(...) return type %q", raw),
		Suggestion: "e.g. table(id int, name text)",
	}
	open := strings.Index(t, "(")
	end := strings.LastIndex(t, ")")
	if open < 0 || end < open || strings.TrimSpace(t[end+1:]) != "" {
		return invalid
	}
	inner := strings.TrimSpace(t[open+1 : end])
	if inner == "" {
		return invalid
	}
	for _, col := range splitTopLevelCommas(inner) {
		parts := strings.Fields(strings.TrimSpace(col))
		if len(parts) < 2 || !rpcColumnNameRE.MatchString(parts[0]) {
			return invalid
		}
	}
	return nil
}

// isRPCTypeToken reports whether s is one type reference: an identifier
// (optionally schema-qualified, parameterized, and/or an array), or one of the
// standard multiword types (see multiwordScalarTypes).
func isRPCTypeToken(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	if multiwordScalarTypes[strings.TrimSuffix(s, "[]")] {
		return true
	}
	return rpcTypeTokenRE.MatchString(s)
}

// splitTopLevelCommas splits on commas that are not nested inside parentheses,
// so a column type like numeric(10,2) stays intact in a table(...) return type.
func splitTopLevelCommas(s string) []string {
	var parts []string
	depth, start := 0, 0
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	return append(parts, s[start:])
}

// codeFunctionNameRE enforces safe URL path segments for code function names.
// Must start with an alphanumeric character, followed by alphanumerics, hyphens, or underscores.
var codeFunctionNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

func validateCodeFunctions(functions map[string]domain.CodeFunction) domain.ValidationErrors {
	var errs domain.ValidationErrors
	for name, fn := range functions {
		path := fmt.Sprintf("functions.%s", name)

		// Detect old-RPC-shape accidentally left under functions: (runtime and file both unset).
		// This is a strong signal the user copy-pasted a Postgres function block, but it also
		// covers an empty/stub entry where the user simply forgot to fill in the fields.
		if fn.Runtime == "" && fn.File == "" {
			errs = append(errs, &domain.ValidationError{
				Path:       path,
				Message:    fmt.Sprintf("function %q: runtime and file are required", name),
				Suggestion: "If this is a Postgres function, move it to the `rpc:` block.",
			})
			continue
		}

		if !codeFunctionNameRE.MatchString(name) {
			errs = append(errs, &domain.ValidationError{
				Path:       path,
				Message:    fmt.Sprintf("invalid function name %q", name),
				Suggestion: "Use letters, digits, hyphens or underscores; must not start with a hyphen.",
			})
		}

		if fn.Runtime != "node" {
			errs = append(errs, &domain.ValidationError{
				Path:       path + ".runtime",
				Message:    fmt.Sprintf("unsupported runtime %q", fn.Runtime),
				Suggestion: `Supported: "node"`,
			})
		}

		if fn.File == "" {
			errs = append(errs, &domain.ValidationError{
				Path:    path + ".file",
				Message: "file is required",
			})
		}

		if fn.Timeout != "" {
			if _, err := time.ParseDuration(fn.Timeout); err != nil {
				errs = append(errs, &domain.ValidationError{
					Path:       path + ".timeout",
					Message:    fmt.Sprintf("invalid timeout %q: %v", fn.Timeout, err),
					Suggestion: `Use a Go duration string, e.g. "30s", "1m30s"`,
				})
			}
		}
	}
	return errs
}

// uniqueSystemTargets are the only auth/storage columns with a unique constraint.
var uniqueSystemTargets = map[string]map[string]domain.Field{
	"auth.users":          {"id": {Type: "uuid", PrimaryKey: true}, "email": {Type: "text"}},
	"auth.identities":     {"id": {Type: "bigint", PrimaryKey: true}},
	"auth.refresh_tokens": {"id": {Type: "bigint", PrimaryKey: true}},
	"auth.mfa_factors":    {"id": {Type: "uuid", PrimaryKey: true}},
	"auth.mfa_challenges": {"id": {Type: "uuid", PrimaryKey: true}},
	"auth.flow_state":     {"id": {Type: "uuid", PrimaryKey: true}},
	"storage.objects":     {"id": {Type: "uuid", PrimaryKey: true}},
}

type fkTarget struct {
	schema, table, col string
	fields             map[string]domain.Field
	known              bool // table resolved in a checked schema
	err                *domain.ValidationError
	warn               *domain.ValidationError
}

func fkSchemas(tables map[string]domain.Table) []string {
	set := map[string]bool{"public": true, "auth": true, "storage": true}
	for _, t := range tables {
		set[t.EffectiveSchema()] = true
	}
	return slices.Sorted(maps.Keys(set))
}

// resolveFK classifies one foreign key reference against the declared tables.
func resolveFK(tables map[string]domain.Table, schemas []string, emailAuth bool, ref, path string) (fkTarget, bool) {
	schema, table, col, err := domain.ParseFKReference(ref)
	if err != nil {
		return fkTarget{}, false
	}
	t := fkTarget{schema: schema, table: table, col: col}
	full := schema + "." + table
	fail := func(msg, sugg string) fkTarget {
		t.err = &domain.ValidationError{Path: path, Message: msg, Suggestion: sugg}
		return t
	}
	cols, ok := uniqueSystemTargets[full]
	if full == "auth.one_time_tokens" && emailAuth {
		cols, ok = map[string]domain.Field{"id": {Type: "bigint", PrimaryKey: true}}, true
	}
	if ok {
		if f, ok := cols[col]; ok {
			t.fields, t.known = map[string]domain.Field{col: f}, true
			return t, true
		}
		return fail(fmt.Sprintf("%s.%s has no unique constraint, so Postgres rejects the foreign key", full, col),
			fmt.Sprintf("Reference %s.id instead", full)), true
	}
	switch schema {
	case "auth", "storage":
		t.warn = &domain.ValidationError{Path: path, Message: fmt.Sprintf("%s is not checked: instancez cannot verify it has a unique column %q", full, col)}
		return t, true
	}
	if !slices.Contains(schemas, schema) {
		sugg := ""
		if near := closest(schema, schemas); near != "" {
			sugg = fmt.Sprintf("did you mean %s.%s.%s?", near, table, col)
			if near == "auth" || near == "storage" {
				return fail(fmt.Sprintf("unknown schema %q", schema), sugg), true
			}
		}
		t.warn = &domain.ValidationError{Path: path, Message: fmt.Sprintf("schema %q is not declared in this config, so the reference is not checked", schema), Suggestion: sugg}
		return t, true
	}
	if tb, ok := tables[table]; ok && tb.EffectiveSchema() == schema {
		t.fields, t.known = tb.FieldMap(), true
		if _, ok := t.fields[col]; !ok {
			return fail(fmt.Sprintf("references %s.%s but column %q does not exist on table %q", table, col, col, table), ""), true
		}
		return t, true
	}
	if tb, ok := tables[table]; ok && schema == "public" {
		return fail(fmt.Sprintf("table %q is in schema %q", table, tb.EffectiveSchema()), fmt.Sprintf("Reference it as %s.%s.%s", tb.EffectiveSchema(), table, col)), true
	}
	if schema != "public" {
		t.warn = &domain.ValidationError{Path: path, Message: fmt.Sprintf("table %q is not declared in schema %q, so the reference is not checked", table, schema)}
		return t, true
	}
	sugg := fmt.Sprintf("Define a %q table or check spelling", table)
	if table == "users" {
		sugg = fmt.Sprintf("did you mean auth.users.%s?", col)
	}
	return fail(fmt.Sprintf("references table %q which does not exist", table), sugg), true
}

func fkPath(tableName, fieldName string) string {
	return fmt.Sprintf("tables.%s.fields.%s.foreign_key", tableName, fieldName)
}

// checkForeignKeys resolves every foreign key once, returning provable errors and unverifiable-target warnings.
func checkForeignKeys(tables map[string]domain.Table, auth *domain.Auth) (errs, warns domain.ValidationErrors) {
	emailAuth := auth != nil && auth.Email != nil
	schemas := fkSchemas(tables)
	byName := domain.ResolverOver(tables)
	for _, tableName := range slices.Sorted(maps.Keys(tables)) {
		for _, field := range tables[tableName].Fields {
			if field.ForeignKey == nil || field.ForeignKey.References == "" {
				continue
			}
			p := fkPath(tableName, field.Name)
			t, ok := resolveFK(tables, schemas, emailAuth, field.ForeignKey.References, p+".references")
			if !ok {
				continue // already caught by structural validation
			}
			if t.warn != nil {
				warns = append(warns, t.warn)
			}
			if t.err != nil {
				errs = append(errs, t.err)
				continue
			}
			if !t.known {
				continue
			}
			resolve := func(table, col string) (domain.Field, bool) {
				if f, ok := t.fields[col]; ok && table == t.table {
					return f, true
				}
				return byName(table, col)
			}
			fkType := domain.EffectiveType(field, resolve)
			refType := domain.EffectiveType(t.fields[t.col], resolve)
			if !domain.FKCompatible(fkType, refType) {
				errs = append(errs, &domain.ValidationError{
					Path:       p + ".type",
					Message:    fmt.Sprintf("column type %q does not match referenced %s.%s type %q", fkType, t.table, t.col, refType),
					Suggestion: fmt.Sprintf("declare \"type: %s\" on %q, or change the reference", refType, field.Name),
				})
			}
		}
	}
	return errs, warns
}

// fieldRefWarnings flags the field-level ref and on_delete keys, which nothing reads.
func fieldRefWarnings(tables map[string]domain.Table) domain.ValidationErrors {
	var ws domain.ValidationErrors
	for _, tableName := range slices.Sorted(maps.Keys(tables)) {
		for _, f := range tables[tableName].Fields {
			p := fmt.Sprintf("tables.%s.fields.%s", tableName, f.Name)
			if f.Ref != "" {
				sugg := "Remove it; storage references are not implemented"
				if strings.HasPrefix(f.Ref, "auth.") {
					sugg = fmt.Sprintf("Use foreign_key: {references: %s}", f.Ref)
				}
				ws = append(ws, &domain.ValidationError{Path: p + ".ref", Message: fmt.Sprintf("ref %q has no effect", f.Ref), Suggestion: sugg})
			}
			switch {
			case f.OnDelete != "" && f.ForeignKey != nil:
				ws = append(ws, &domain.ValidationError{Path: p + ".on_delete", Message: "field-level on_delete has no effect", Suggestion: "Remove it, or move it under foreign_key"})
			case f.OnDelete != "":
				ws = append(ws, &domain.ValidationError{Path: p + ".on_delete", Message: "on_delete has no effect without foreign_key", Suggestion: "Remove it"})
			}
		}
	}
	return ws
}

// compositePKFKWarnings flags FKs to one column of a composite primary key.
func compositePKFKWarnings(tables map[string]domain.Table) domain.ValidationErrors {
	var ws domain.ValidationErrors
	for _, tableName := range slices.Sorted(maps.Keys(tables)) {
		for _, field := range tables[tableName].Fields {
			if field.ForeignKey == nil {
				continue
			}
			schema, refTable, refCol, err := domain.ParseFKReference(field.ForeignKey.References)
			if err != nil || schema != "public" {
				continue
			}
			target, ok := tables[refTable].GetField(refCol)
			if !ok || !isBareCompositePKMember(tables[refTable], target) {
				continue
			}
			msg := fmt.Sprintf("references %s.%s, which is only part of a composite primary key; "+
				"Postgres rejects a new foreign key to it (no unique constraint matching given keys)", refTable, refCol)
			if target.Unique {
				msg += "; unique: true adds no constraint to an existing column"
			}
			ws = append(ws, &domain.ValidationError{
				Path:       fmt.Sprintf("tables.%s.fields.%s.foreign_key.references", tableName, field.Name),
				Message:    msg,
				Suggestion: fmt.Sprintf("Add a unique index on %s(%s): indexes: [{columns: [%s], unique: true}]", refTable, refCol, refCol),
			})
		}
	}
	return ws
}

// isBareCompositePKMember reports whether f is in a 2+ column primary key with no single-column unique index.
func isBareCompositePKMember(t domain.Table, f domain.Field) bool {
	if !f.PrimaryKey {
		return false
	}
	if len(t.PrimaryKeyColumns()) < 2 {
		return false
	}
	for _, idx := range t.Indexes {
		if idx.Unique && idx.Where == "" && len(idx.Columns) == 1 && idx.Columns[0] == f.Name {
			return false
		}
	}
	return true
}

// validateFieldType checks if a type string looks like a valid Postgres type.
func validateFieldType(path, typ string) domain.ValidationErrors {
	var errs domain.ValidationErrors
	if typ == "" {
		return errs
	}

	// Normalize: strip array suffix, parameterization
	base := strings.TrimSuffix(typ, "[]")
	if idx := strings.Index(base, "("); idx != -1 {
		base = base[:idx]
	}
	base = strings.ToLower(strings.TrimSpace(base))

	// "double precision" is two words
	if base == "double precision" || base == "double" {
		return errs
	}

	if !validPostgresTypes[base] {
		errs = append(errs, &domain.ValidationError{
			Path:       path + ".type",
			Message:    fmt.Sprintf("unknown type %q", typ),
			Suggestion: didYouMean(suggestType(base)),
		})
	}
	return errs
}

func validateDefault(path string, val any, colType string) domain.ValidationErrors {
	var errs domain.ValidationErrors
	switch v := val.(type) {
	case string:
		lower := strings.ToLower(v)
		// Check if it's a SQL function call (contains parens or is a known keyword)
		if strings.Contains(v, "(") || lower == "current_date" || lower == "current_time" {
			if !IsAllowedDefault(lower) {
				errs = append(errs, &domain.ValidationError{
					Path:       path + ".default",
					Message:    fmt.Sprintf("SQL expression %q is not in the allowed defaults list", v),
					Suggestion: "Allowed: now(), uuid_v7(), uuid_v4(), current_date, current_time, auth.uid(), auth.role(), auth.email(), auth.jwt()",
				})
			} else if fits, ok := authDefaultTypes[lower]; ok && !fits(strings.ToLower(colType)) {
				errs = append(errs, &domain.ValidationError{
					Path:    path + ".default",
					Message: fmt.Sprintf("default %s does not fit column type %s", v, colType),
				})
			}
		}
		// Plain string literals are always OK
	case int, int64, float64, bool:
		// Literal values are always OK
	default:
		errs = append(errs, &domain.ValidationError{
			Path:    path + ".default",
			Message: fmt.Sprintf("unsupported default value type %T", val),
		})
	}
	return errs
}

func isNumericType(typ string) bool {
	lower := strings.ToLower(strings.TrimSpace(typ))
	if lower == "int" {
		return true
	}
	for _, p := range []string{"smallint", "integer", "int2", "int4", "int8", "bigint", "serial", "smallserial", "bigserial", "numeric", "decimal", "real", "double", "float"} {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

func isStringType(typ string) bool {
	lower := strings.ToLower(typ)
	return lower == "text" || strings.HasPrefix(lower, "varchar") || strings.HasPrefix(lower, "char")
}

func isValidSize(s string) bool {
	s = strings.ToUpper(strings.TrimSpace(s))
	for _, suffix := range []string{"KB", "MB", "GB", "TB"} {
		if strings.HasSuffix(s, suffix) {
			num := strings.TrimSuffix(s, suffix)
			num = strings.TrimSpace(num)
			if num == "" {
				return false
			}
			for _, c := range num {
				if (c < '0' || c > '9') && c != '.' {
					return false
				}
			}
			return true
		}
	}
	return false
}

// ValidateFunctionFiles checks that each declared code function's file actually
// exists on disk relative to projectDir. This is separate from Validate because
// it requires filesystem access — call it from commands that have local project
// context (inz bundle, inz validate).
func ValidateFunctionFiles(cfg *domain.Config, projectDir string) domain.ValidationErrors {
	if len(cfg.Functions) == 0 {
		return nil
	}
	var errs domain.ValidationErrors
	for name, fn := range cfg.Functions {
		if fn.File == "" {
			continue // already caught by Validate
		}
		p := filepath.Join(projectDir, fn.File)
		if _, err := os.Stat(p); os.IsNotExist(err) {
			errs = append(errs, &domain.ValidationError{
				Path:       fmt.Sprintf("functions.%s.file", name),
				Message:    fmt.Sprintf("file %q not found", fn.File),
				Suggestion: fmt.Sprintf("Create %s relative to the project directory, or check the path", fn.File),
			})
		}
	}
	return errs
}
