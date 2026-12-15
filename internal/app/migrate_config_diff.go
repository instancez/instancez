package app

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/instancez/instancez/internal/domain"
)

// configDiff holds the DDL statements needed to reconcile the old config with
// the new one. Removal DDL runs before creation DDL in Plan so that renamed
// objects don't collide.
type configDiff struct {
	Removals    []string // DROP TABLE, DROP COLUMN, DROP INDEX, DROP POLICY, DROP FUNCTION
	Additions   []string // CREATE TABLE, ALTER TABLE ADD COLUMN, CREATE INDEX, CREATE POLICY
	Renames     []string // ALTER TABLE RENAME TO, ALTER TABLE RENAME COLUMN
	Alterations []string // ALTER TABLE ALTER COLUMN TYPE, SET/DROP NOT NULL

	// Destroys names the objects whose data does not survive this diff —
	// tables and columns, as "users" or "users.email". Indexes, policies and
	// functions are excluded: they are rebuilt idempotently on every migration.
	// Recorded by the same loops that emit the DROP DDL so the two can't drift.
	Destroys []string

	// PKChanges lists live tables whose primary key columns would change.
	PKChanges []pkChange
}

// diffConfigs compares an old config (from the last migration) against the new
// config and returns DDL statements for objects that were removed, added, or changed.
func diffConfigs(old, new *domain.Config) configDiff {
	var diff configDiff

	if old == nil {
		return diff
	}

	// Resolve declared renames first and diff against the post-rename names, so
	// everything below sees a matching name and emits no drop/add for them.
	old, diff.Renames = applyRenames(old, new)

	diff.PKChanges = diffPrimaryKeys(old, new)

	// Removals (order: policies → indexes → columns → tables → storage → functions)
	diff.Removals = append(diff.Removals, diffRemovedRLSPolicies(old, new)...)
	diff.Removals = append(diff.Removals, diffRemovedIndexes(old, new)...)

	droppedCols, colNames := diffRemovedColumns(old, new)
	diff.Removals = append(diff.Removals, droppedCols...)
	diff.Destroys = append(diff.Destroys, colNames...)

	droppedTables, tableNames := diffRemovedTables(old, new)
	diff.Removals = append(diff.Removals, droppedTables...)
	diff.Destroys = append(diff.Destroys, tableNames...)

	diff.Removals = append(diff.Removals, diffRemovedGuards(old, new)...)
	diff.Removals = append(diff.Removals, diffRemovedRealtimeTriggers(old, new)...)
	diff.Removals = append(diff.Removals, diffRemovedRealtimePolicies(old, new)...)
	diff.Removals = append(diff.Removals, diffRemovedStorageRLS(old, new)...)
	diff.Removals = append(diff.Removals, diffRemovedRPCFunctions(old, new)...)

	// Additions (order: auth → tables → columns → storage → events)
	diff.Additions = append(diff.Additions, diffNewAuth(old, new)...)
	diff.Additions = append(diff.Additions, diffIndexesOnLiveColumns(old, new)...)
	diff.Additions = append(diff.Additions, diffNewTables(old, new)...)
	diff.Additions = append(diff.Additions, diffNewColumns(old, new)...)
	diff.Additions = append(diff.Additions, diffNewStorage(old, new)...)

	// Alterations (type changes, nullability changes)
	diff.Alterations = append(diff.Alterations, diffColumnChanges(old, new)...)

	return diff
}

// --- Renames ---

// applyRenames returns a copy of old with every declared `renamed_from` applied
// to its table and column names, plus the RENAME DDL that performs the same
// change in Postgres. Diffing against the rewritten config is what keeps a
// rename from surfacing as a drop plus an add.
//
// A rename is skipped when the source is missing or the target name is already
// live in old. That makes it idempotent: after the rename lands, the stored
// config carries the new name, so leaving `renamed_from` in the YAML does
// nothing on later migrations.
func applyRenames(old, new *domain.Config) (*domain.Config, []string) {
	rewritten := *old
	rewritten.Tables = make(map[string]domain.Table, len(old.Tables))
	for name, table := range old.Tables {
		rewritten.Tables[name] = table
	}

	var ddl []string

	// Tables first, so the column renames below can address the new name.
	for _, newName := range sortedKeys(new.Tables) {
		src := new.Tables[newName].RenamedFrom
		if src == "" {
			continue
		}
		if _, targetLive := rewritten.Tables[newName]; targetLive {
			continue
		}
		table, ok := rewritten.Tables[src]
		if !ok {
			continue
		}
		delete(rewritten.Tables, src)
		rewritten.Tables[newName] = table
		// RENAME TO takes a bare name (it can't move schemas); only the source
		// side is schema-qualified.
		ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s RENAME TO %s;",
			qualifiedTableName(src, table), newName))
		if table.HasGuards() {
			// CASCADE drops the renamed table's trigger; the guard pass recreates it on the new function.
			ddl = append(ddl, fmt.Sprintf("DROP FUNCTION IF EXISTS %s() CASCADE;", guardFuncName(src, table)))
		}
	}

	for _, tableName := range sortedKeys(new.Tables) {
		table, ok := rewritten.Tables[tableName]
		if !ok {
			continue // newly created table; nothing inside it to rename
		}
		for _, newField := range new.Tables[tableName].Fields {
			src := newField.RenamedFrom
			if src == "" {
				continue
			}
			fields := table.FieldMap()
			if _, targetLive := fields[newField.Name]; targetLive {
				continue
			}
			if _, ok := fields[src]; !ok {
				continue
			}
			// Copy before renaming: the slice header came from the caller's
			// config and its backing array is shared.
			renamed := make([]domain.Field, len(table.Fields))
			copy(renamed, table.Fields)
			for i := range renamed {
				if renamed[i].Name == src {
					renamed[i].Name = newField.Name
				}
			}
			table.Fields = renamed
			rewritten.Tables[tableName] = table
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s RENAME COLUMN %s TO %s;",
				qualifiedTableName(tableName, table), src, newField.Name))
		}
	}

	return &rewritten, ddl
}

// --- Removal functions ---

// diffRemovedTables returns DROP TABLE statements for tables in old but not
// new, alongside the names of the tables being destroyed.
func diffRemovedTables(old, new *domain.Config) (ddl, destroyed []string) {
	// Reverse topological order drops children before the parents they
	// reference. Without CASCADE, dropping a parent first fails on the child's
	// still-live FK. orderTables seeds from sorted names, so this stays
	// deterministic.
	ordered := orderTables(old.Tables)
	for i := len(ordered) - 1; i >= 0; i-- {
		name := ordered[i]
		if _, exists := new.Tables[name]; !exists {
			destroyed = append(destroyed, qualifiedTableName(name, old.Tables[name]))
			// No CASCADE: a surviving child table's FK constraint depends on
			// this table, and nothing re-creates constraints on existing
			// tables. CASCADE would drop the FK silently and permanently, so
			// let Postgres refuse and roll the migration back instead.
			ddl = append(ddl, fmt.Sprintf("DROP TABLE IF EXISTS %s;", qualifiedTableName(name, old.Tables[name])))
		}
	}
	return ddl, destroyed
}

// diffRemovedColumns returns DROP COLUMN statements for columns removed from
// tables that still exist, alongside the "table.column" names being destroyed.
func diffRemovedColumns(old, new *domain.Config) (ddl, destroyed []string) {
	for _, tableName := range sortedKeys(old.Tables) {
		oldTable := old.Tables[tableName]
		newTable, exists := new.Tables[tableName]
		if !exists {
			continue // table itself is being dropped
		}
		qual := qualifiedTableName(tableName, oldTable)
		newFieldMap := newTable.FieldMap()
		for _, field := range oldTable.Fields {
			if _, exists := newFieldMap[field.Name]; !exists {
				destroyed = append(destroyed, qual+"."+field.Name)
				ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s DROP COLUMN IF EXISTS %s;", qual, field.Name))
			}
		}
	}
	return ddl, destroyed
}

// diffRemovedIndexes returns DROP INDEX statements for indexes that existed in
// old but are no longer in new.
func diffRemovedIndexes(old, new *domain.Config) []string {
	var ddl []string
	for _, tableName := range sortedKeys(old.Tables) {
		oldTable := old.Tables[tableName]
		newTable, tableExists := new.Tables[tableName]

		for _, idx := range oldTable.Indexes {
			// The index lives in the table's schema, so DROP INDEX must
			// schema-qualify the index name (the name itself is unqualified,
			// matching generateIndexes).
			indexName := fmt.Sprintf("idx_%s_%s", tableName, strings.Join(idx.Columns, "_"))
			if s := oldTable.EffectiveSchema(); s != "public" {
				indexName = s + "." + indexName
			}
			if !tableExists || !hasIndex(newTable.Indexes, idx) {
				ddl = append(ddl, fmt.Sprintf("DROP INDEX IF EXISTS %s;", indexName))
			}
		}
	}
	return ddl
}

// diffRemovedGuards drops the guard trigger and function once a table no longer has guarded fields.
func diffRemovedGuards(old, new *domain.Config) []string {
	var ddl []string
	for _, name := range sortedKeys(old.Tables) {
		oldTable := old.Tables[name]
		if !oldTable.HasGuards() {
			continue
		}
		newTable, exists := new.Tables[name]
		moved := exists && newTable.HasGuards() && guardFuncName(name, newTable) != guardFuncName(name, oldTable)
		if exists && newTable.HasGuards() && !moved {
			continue
		}
		if exists && !moved {
			ddl = append(ddl, fmt.Sprintf("DROP TRIGGER IF EXISTS %s ON %s;", guardTrigger, qualifiedTableName(name, oldTable)))
		}
		cascade := ""
		if moved {
			cascade = " CASCADE"
		}
		ddl = append(ddl, fmt.Sprintf("DROP FUNCTION IF EXISTS %s()%s;", guardFuncName(name, oldTable), cascade))
	}
	return ddl
}

// hasIndex reports whether an identical index (columns, uniqueness, WHERE)
// exists; a same-columns index that changed keeps its name, so it must be
// dropped rather than silently no-op'd by CREATE INDEX IF NOT EXISTS.
func hasIndex(indexes []domain.Index, target domain.Index) bool {
	for _, idx := range indexes {
		if idx.Same(target) {
			return true
		}
	}
	return false
}

// diffRemovedRLSPolicies returns DROP POLICY statements for policies that
// existed in old but are no longer in new.
func diffRemovedRLSPolicies(old, new *domain.Config) []string {
	var ddl []string
	for _, tableName := range sortedKeys(old.Tables) {
		oldTable := old.Tables[tableName]
		newTable, tableExists := new.Tables[tableName]
		if !tableExists {
			continue // table drop cascades policies
		}

		qual := qualifiedTableName(tableName, oldTable)
		oldPolicies := rlsPolicyNames(tableName, oldTable.RLS)
		newPolicies := rlsPolicyNames(tableName, newTable.RLS)

		for _, name := range oldPolicies {
			if !slices.Contains(newPolicies, name) {
				ddl = append(ddl, fmt.Sprintf("DROP POLICY IF EXISTS %s ON %s;", name, qual))
			}
		}

		// Losing the last policy under rls_enabled: true keeps deny-all.
		if oldTable.EffectiveRLSEnabled() && !newTable.EffectiveRLSEnabled() {
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s DISABLE ROW LEVEL SECURITY;", qual))
		}
	}
	return ddl
}

func rlsPolicyNames(tableName string, policies []domain.RLSPolicy) []string {
	var names []string
	for i, policy := range policies {
		for _, op := range policy.Operations {
			names = append(names, fmt.Sprintf("%s_%s_%d", tableName, op, i))
		}
	}
	return names
}

// diffRemovedStorageRLS returns DROP POLICY statements for storage policies
// that existed in old but are no longer in new.
func diffRemovedStorageRLS(old, new *domain.Config) []string {
	var ddl []string
	for _, bucketName := range sortedKeys(old.Storage) {
		oldBucket := old.Storage[bucketName]
		newBucket, bucketExists := new.Storage[bucketName]

		// Drop public select policy if bucket removed or no longer public
		if oldBucket.Public && (!bucketExists || !newBucket.Public) {
			policyName := policyIdent(fmt.Sprintf("%s_public_select", bucketName))
			ddl = append(ddl, fmt.Sprintf("DROP POLICY IF EXISTS %s ON storage.objects;", policyName))
		}

		oldPolicies := storageRLSPolicyNames(bucketName, oldBucket.RLS)
		var newPolicies []string
		if bucketExists {
			newPolicies = storageRLSPolicyNames(bucketName, newBucket.RLS)
		}

		for _, name := range oldPolicies {
			if !slices.Contains(newPolicies, name) {
				ddl = append(ddl, fmt.Sprintf("DROP POLICY IF EXISTS %s ON storage.objects;", policyIdent(name)))
			}
		}
	}
	return ddl
}

func storageRLSPolicyNames(bucketName string, policies []domain.RLSPolicy) []string {
	var names []string
	for i, policy := range policies {
		for _, op := range policy.Operations {
			names = append(names, fmt.Sprintf("storage_%s_%s_%d", bucketName, op, i))
		}
	}
	return names
}

// diffRemovedRPCFunctions returns DROP FUNCTION statements for functions removed
// from new, and for functions whose signature changed. CREATE OR REPLACE can't
// reconcile a signature change, so the old function is dropped by its old
// signature first and rebuilt by the idempotent re-emit in planUpdate.
func diffRemovedRPCFunctions(old, new *domain.Config) []string {
	var ddl []string
	managed := managedPolicyNames(new)
	for _, name := range sortedKeys(old.RPC) {
		oldFn := old.RPC[name]
		newFn, exists := new.RPC[name]
		if exists && !rpcSignatureChanged(oldFn, newFn) {
			continue
		}
		ddl = append(ddl, dropPoliciesUsing(name, oldFn, managed))
		ddl = append(ddl, fmt.Sprintf("DROP FUNCTION IF EXISTS public.\"%s\"(%s);", name, rpcFunctionDropSig(oldFn)))
	}
	return ddl
}

// managedPolicyNames lists cfg's policies as schema.table.policy, truncated like Postgres.
func managedPolicyNames(cfg *domain.Config) []string {
	var names []string
	for _, t := range sortedKeys(cfg.Tables) {
		prefix := cfg.Tables[t].EffectiveSchema() + "." + t + "."
		for _, p := range rlsPolicyNames(t, cfg.Tables[t].RLS) {
			names = append(names, prefix+p[:min(len(p), 63)])
		}
	}
	for _, b := range sortedKeys(cfg.Storage) {
		for _, p := range storageRLSPolicyNames(b, cfg.Storage[b].RLS) {
			names = append(names, "storage.objects."+p[:min(len(p), 63)])
		}
	}
	return names
}

// dropPoliciesUsing drops managed policies that call fn so DROP FUNCTION needs no CASCADE; any other dependent aborts.
func dropPoliciesUsing(name string, fn domain.Function, managed []string) string {
	return fmt.Sprintf(`DO $$
DECLARE r record;
BEGIN
  FOR r IN SELECT DISTINCT p.polname, n.nspname, c.relname
    FROM pg_depend d JOIN pg_policy p ON p.oid = d.objid
    JOIN pg_class c ON c.oid = p.polrelid JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE d.classid = 'pg_policy'::regclass AND d.refclassid = 'pg_proc'::regclass
      AND d.refobjid = to_regprocedure('public."%[1]s"(%[2]s)')
  LOOP
    IF format('%%s.%%s.%%s', r.nspname, r.relname, r.polname) = ANY ('{%[3]s}'::text[]) THEN
      EXECUTE format('DROP POLICY %%I ON %%I.%%I', r.polname, r.nspname, r.relname);
    ELSE
      RAISE EXCEPTION 'rpc %[1]s is still used by policy %% on %%.%%', r.polname, r.nspname, r.relname
        USING HINT = 'Remove that policy or its call to %[1]s first.';
    END IF;
  END LOOP;
END $$;`, name, rpcFunctionDropSig(fn), strings.Join(managed, ","))
}

// rpcsCalledByStorage returns the rpcs that some bucket policy expression calls.
func rpcsCalledByStorage(storage map[string]domain.Bucket, rpcs []string) []string {
	var called []string
	for _, fn := range rpcs {
		for _, b := range storage {
			if slices.ContainsFunc(b.RLS, func(p domain.RLSPolicy) bool { return callsRPC(p, fn) }) {
				called = append(called, fn)
				break
			}
		}
	}
	return called
}

// denyPoliciesCalling returns a copy of storage where policies calling a missing rpc deny everything.
func denyPoliciesCalling(storage map[string]domain.Bucket, missing []string) map[string]domain.Bucket {
	out := make(map[string]domain.Bucket, len(storage))
	for name, b := range storage {
		b.RLS = slices.Clone(b.RLS)
		for i, p := range b.RLS {
			if !slices.ContainsFunc(missing, func(fn string) bool { return callsRPC(p, fn) }) {
				continue
			}
			if p.Using != "" {
				b.RLS[i].Using = "false"
			}
			if p.WithCheck != "" {
				b.RLS[i].WithCheck = "false"
			}
		}
		out[name] = b
	}
	return out
}

func callsRPC(p domain.RLSPolicy, fn string) bool {
	re := regexp.MustCompile(`(?i)(^|[^a-z0-9_$])"?` + regexp.QuoteMeta(fn) + `"?\s*\(`)
	return re.MatchString(p.Using) || re.MatchString(p.WithCheck)
}

// rpcSignatureChanged reports whether a change breaks CREATE OR REPLACE: arg
// count, any arg name or type, the return type, or a removed arg default (types
// normalized so int/integer don't force a needless recreate).
func rpcSignatureChanged(old, new domain.Function) bool {
	if len(old.Args) != len(new.Args) {
		return true
	}
	for i := range old.Args {
		if old.Args[i].Name != new.Args[i].Name {
			return true
		}
		if domain.Normalize(old.Args[i].Type) != domain.Normalize(new.Args[i].Type) {
			return true
		}
		// Postgres refuses to remove a parameter default via CREATE OR REPLACE.
		if old.Args[i].Default != nil && new.Args[i].Default == nil {
			return true
		}
	}
	return domain.Normalize(old.Returns.Type) != domain.Normalize(new.Returns.Type)
}

// rpcFunctionDropSig builds the argument type list needed for DROP FUNCTION
// to resolve overloaded names.
func rpcFunctionDropSig(fn domain.Function) string {
	types := make([]string, len(fn.Args))
	for i, a := range fn.Args {
		types[i] = a.Type
	}
	return strings.Join(types, ", ")
}

// --- Addition functions ---

// pkChange is a table whose config primary key columns differ between two configs.
type pkChange struct {
	Table, Qual string
	Old, New    []string
}

func (c pkChange) String() string {
	return fmt.Sprintf("%s: (%s) -> (%s)", c.Table, strings.Join(c.Old, ", "), strings.Join(c.New, ", "))
}

// diffPrimaryKeys reports tables in both configs whose primary key columns differ.
// Swapping the PK by dropping its column and adding one new PK column is allowed.
func diffPrimaryKeys(old, new *domain.Config) []pkChange {
	var changes []pkChange
	for _, name := range sortedKeys(new.Tables) {
		oldTable, ok := old.Tables[name]
		if !ok {
			continue
		}
		newTable := new.Tables[name]
		oldPK, newPK := oldTable.PrimaryKeyColumns(), newTable.PrimaryKeyColumns()
		if sameColumns(oldPK, newPK) {
			continue
		}
		newFields := newTable.FieldMap()
		oldFields := oldTable.FieldMap()
		oldPKDropped := slices.ContainsFunc(oldPK, func(c string) bool { _, ok := newFields[c]; return !ok })
		_, newPKExisted := oldFields[cmp.Or(newPK...)]
		if oldPKDropped && len(newPK) == 1 && !newPKExisted {
			continue
		}
		changes = append(changes, pkChange{Table: name, Qual: qualifiedTableName(name, newTable), Old: oldPK, New: newPK})
	}
	return changes
}

func sameColumns(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// diffNewAuth returns DDL for auth table additions. If auth is newly added,
// generates the full auth schema. If auth already existed, handles additive
// schema changes (email verification).
func diffNewAuth(old, new *domain.Config) []string {
	if new.Auth == nil {
		return nil
	}
	if old.Auth == nil {
		return generateAuthTables(new.Auth)
	}
	var ddl []string
	// Heal deployments from before refresh tokens were always-on: an existing
	// auth block may predate the table and diffNewTables never sees it since
	// it isn't declared in domain.Config.Tables.
	ddl = append(ddl, refreshTokensDDL)
	// Handle transition to email verification
	if new.Auth.Email != nil && old.Auth.Email == nil {
		ddl = append(ddl, `CREATE TABLE IF NOT EXISTS auth.one_time_tokens (
  id BIGSERIAL PRIMARY KEY,
  user_id UUID NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE,
  token TEXT NOT NULL UNIQUE,
  purpose TEXT NOT NULL DEFAULT 'signup',
  email TEXT,
  code TEXT,
  attempts INT NOT NULL DEFAULT 0,
  expires_at TIMESTAMPTZ NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);`)
		ddl = append(ddl, `CREATE INDEX IF NOT EXISTS idx_one_time_tokens_email_code ON auth.one_time_tokens (email, code);`)
	}
	return append(ddl, authHealDDL...)
}

// sameLiveType reports a column present in both tables whose type is unchanged.
func sameLiveType(col string, oldTable, newTable domain.Table, old, new *domain.Config) bool {
	of, ok := oldTable.GetField(col)
	nf, ok2 := newTable.GetField(col)
	return ok && ok2 && domain.Normalize(effectiveType(of, old.Tables)) == domain.Normalize(effectiveType(nf, new.Tables))
}

// diffIndexesOnLiveColumns emits new plain unique indexes on live, unretyped columns, so a new FK can rely on them.
func diffIndexesOnLiveColumns(old, new *domain.Config) []string {
	var ddl []string
	for _, name := range orderTables(new.Tables) {
		oldTable, exists := old.Tables[name]
		if !exists {
			continue
		}
		table := new.Tables[name]
		table.Indexes = slices.DeleteFunc(slices.Clone(table.Indexes), func(idx domain.Index) bool {
			return !idx.Unique || idx.Where != "" || slices.ContainsFunc(oldTable.Indexes, idx.Same) ||
				slices.ContainsFunc(idx.Columns, func(c string) bool { return !sameLiveType(c, oldTable, table, old, new) })
		})
		ddl = append(ddl, generateIndexes(name, table)...)
	}
	return ddl
}

// diffNewTables returns CREATE TABLE + CREATE INDEX statements for tables in
// new but not old, in topological (FK-dependency) order.
func diffNewTables(old, new *domain.Config) []string {
	var ddl []string
	ordered := orderTables(new.Tables)
	for _, name := range ordered {
		if _, exists := old.Tables[name]; !exists {
			table := new.Tables[name]
			ddl = append(ddl, generateTable(name, table, new.Tables)...)
			ddl = append(ddl, generateIndexes(name, table)...)
			ddl = append(ddl, generateDeferredFKs(name, table)...)
		}
	}
	return ddl
}

// diffNewColumns returns ALTER TABLE ADD COLUMN statements for fields present
// in new tables but absent from old tables (only for tables that exist in both).
func diffNewColumns(old, new *domain.Config) []string {
	var ddl []string
	tableNames := sortedKeys(new.Tables)
	for _, tableName := range tableNames {
		newTable := new.Tables[tableName]
		oldTable, exists := old.Tables[tableName]
		if !exists {
			continue // new table handled by diffNewTables
		}
		qual := qualifiedTableName(tableName, newTable)
		oldFieldMap := oldTable.FieldMap()
		for _, field := range newTable.Fields {
			fieldName := field.Name
			if _, exists := oldFieldMap[fieldName]; exists {
				continue // existing field, handled by diffColumnChanges
			}
			colDef := formatColumnForAdd(fieldName, field, new.Tables)
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s;", qual, colDef))

			// Constraints for the new column
			if len(field.Enum) > 0 {
				quoted := make([]string, len(field.Enum))
				for i, v := range field.Enum {
					quoted[i] = sqlLiteral(v)
				}
				ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ADD CHECK (%s IN (%s));",
					qual, fieldName, strings.Join(quoted, ", ")))
			}
			if field.Pattern != "" {
				ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ADD CHECK (%s ~ %s);",
					qual, fieldName, sqlLiteral(field.Pattern)))
			}
			if field.Min != nil {
				ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ADD CHECK (%s >= %g);",
					qual, fieldName, *field.Min))
			}
			if field.Max != nil {
				ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ADD CHECK (%s <= %g);",
					qual, fieldName, *field.Max))
			}
			if field.Check != "" {
				ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ADD CHECK (%s);",
					qual, field.Check))
			}
			if field.Unique {
				ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ADD UNIQUE (%s);",
					qual, fieldName))
			}
		}
	}
	return ddl
}

// formatColumnForAdd builds a column definition for ALTER TABLE ADD COLUMN,
// including inline REFERENCES for FK columns.
func formatColumnForAdd(name string, field domain.Field, tables map[string]domain.Table) string {
	def := formatColumn(name, field, tables)
	if field.ForeignKey != nil {
		schema, refTable, refCol, err := domain.ParseFKReference(field.ForeignKey.References)
		if err == nil {
			onDelete := "RESTRICT"
			if field.ForeignKey.OnDelete != "" {
				onDelete = strings.ToUpper(strings.ReplaceAll(field.ForeignKey.OnDelete, "_", " "))
			}
			def += fmt.Sprintf(" REFERENCES %s.%s(%s) ON DELETE %s", schema, refTable, refCol, onDelete)
		}
		// On parse error: omit the REFERENCES clause. Validation runs upstream
		// and rejects malformed references; if it didn't, we'd rather emit a
		// column without a constraint than malformed SQL.
	}
	return def
}

// diffNewStorage returns DDL to create the storage.objects table when storage
// is newly added (present in new but not old).
func diffNewStorage(old, new *domain.Config) []string {
	if len(new.Storage) == 0 {
		return nil
	}
	if len(old.Storage) == 0 {
		return generateStorageTables(new)
	}
	return nil
}

// --- Alteration functions ---

// diffColumnChanges returns ALTER TABLE statements for type changes and
// nullability changes on columns that exist in both old and new configs.
func diffColumnChanges(old, new *domain.Config) []string {
	var ddl, fkDDL []string
	tableNames := sortedKeys(new.Tables)
	for _, tableName := range tableNames {
		newTable := new.Tables[tableName]
		oldTable, exists := old.Tables[tableName]
		if !exists {
			continue // new table, handled elsewhere
		}
		qual := qualifiedTableName(tableName, newTable)
		oldFieldMap := oldTable.FieldMap()
		for _, newField := range newTable.Fields {
			fieldName := newField.Name
			oldField, exists := oldFieldMap[fieldName]
			if !exists {
				continue // new column, handled by diffNewColumns
			}

			newType := domain.Normalize(effectiveType(newField, new.Tables))
			oldType := domain.Normalize(effectiveType(oldField, old.Tables))
			if newType != oldType {
				ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s TYPE %s;",
					qual, fieldName, effectiveType(newField, new.Tables)))
			}

			newRequired := newField.Required || newField.PrimaryKey
			oldRequired := oldField.Required || oldField.PrimaryKey
			if newRequired != oldRequired {
				if newRequired {
					ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET NOT NULL;",
						qual, fieldName))
				} else {
					ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP NOT NULL;",
						qual, fieldName))
				}
			}

			cons, fk := diffColumnConstraints(qual, fieldName, oldField, newField, old, new, newTable.Fields)
			ddl = append(ddl, cons...)
			fkDDL = append(fkDDL, fk...)
		}
	}
	// Foreign keys last, so a referenced unique key added in this migration exists.
	return append(ddl, fkDDL...)
}

// columnChecks lists a field's CHECK expressions in creation order.
func columnChecks(f domain.Field) []string {
	var out []string
	if len(f.Enum) > 0 {
		quoted := make([]string, len(f.Enum))
		for i, v := range f.Enum {
			quoted[i] = sqlLiteral(v)
		}
		out = append(out, fmt.Sprintf("%s IN (%s)", f.Name, strings.Join(quoted, ", ")))
	}
	if f.Pattern != "" {
		out = append(out, fmt.Sprintf("%s ~ %s", f.Name, sqlLiteral(f.Pattern)))
	}
	if f.Min != nil {
		out = append(out, fmt.Sprintf("%s >= %g", f.Name, *f.Min))
	}
	if f.Max != nil {
		out = append(out, fmt.Sprintf("%s <= %g", f.Name, *f.Max))
	}
	if f.Check != "" {
		out = append(out, f.Check)
	}
	return out
}

// dropColumnConstraints drops every constraint of the given pg_constraint type
// that covers exactly this column, whatever Postgres named it.
func dropColumnConstraints(qual, col, contype string) string {
	return fmt.Sprintf(`DO $$ DECLARE r record; BEGIN FOR r IN SELECT conname FROM pg_constraint WHERE conrelid = %[1]s::regclass AND contype = '%[3]s' AND conkey = ARRAY[(SELECT attnum FROM pg_attribute WHERE attrelid = %[1]s::regclass AND attname = %[2]s)] LOOP EXECUTE format('ALTER TABLE %%s DROP CONSTRAINT %%I', %[1]s, r.conname); END LOOP; END $$;`,
		sqlLiteral(qual), sqlLiteral(col), contype)
}

var identRE = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// checksReferenceOtherColumns reports whether any check expression names another column of the table.
// It is a text match, so a column name inside a string literal also counts.
func checksReferenceOtherColumns(checks []string, col string, siblings []domain.Field) bool {
	others := map[string]bool{}
	for _, f := range siblings {
		if f.Name != col {
			others[strings.ToLower(f.Name)] = true
		}
	}
	for _, c := range checks {
		for _, id := range identRE.FindAllString(c, -1) {
			if others[strings.ToLower(id)] {
				return true
			}
		}
	}
	return false
}

// crossColumnCheckGuard refuses to go on while a CHECK covering this column and others still exists.
// The drop below matches single-column constraints only, so the old rule would otherwise stay in force.
func crossColumnCheckGuard(qual, col string) string {
	return fmt.Sprintf(`DO $$ DECLARE names text; BEGIN SELECT string_agg(conname, ', ') INTO names FROM pg_constraint WHERE conrelid = %[1]s::regclass AND contype = 'c' AND cardinality(conkey) > 1 AND conkey @> ARRAY[(SELECT attnum FROM pg_attribute WHERE attrelid = %[1]s::regclass AND attname = %[2]s)]; IF names IS NOT NULL THEN RAISE EXCEPTION 'check on %%.%% spans several columns (constraint: %%); drop it manually (ALTER TABLE ... DROP CONSTRAINT <name>) and redeploy', %[1]s, %[2]s, names; END IF; END $$;`,
		sqlLiteral(qual), sqlLiteral(col))
}

func fkSignature(f domain.Field) string {
	if f.ForeignKey == nil {
		return ""
	}
	return f.ForeignKey.References + "|" + fkOnDelete(f.ForeignKey)
}

// diffColumnConstraints reconciles checks, foreign key, unique and default on a
// column that exists in both configs.
func diffColumnConstraints(qual, col string, oldF, newF domain.Field, old, new *domain.Config, siblings []domain.Field) (ddl, fks []string) {

	oldChecks, newChecks := columnChecks(oldF), columnChecks(newF)
	if !slices.Equal(oldChecks, newChecks) {
		if len(oldChecks) > 0 {
			if checksReferenceOtherColumns(oldChecks, col, siblings) {
				ddl = append(ddl, crossColumnCheckGuard(qual, col))
			}
			ddl = append(ddl, dropColumnConstraints(qual, col, "c"))
		}
		for _, c := range newChecks {
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ADD CHECK (%s);", qual, c))
		}
	}

	if fkSignature(oldF) != fkSignature(newF) {
		if oldF.ForeignKey != nil {
			ddl = append(ddl, dropColumnConstraints(qual, col, "f"))
		}
		if newF.ForeignKey != nil {
			if schema, refTable, refCol, err := domain.ParseFKReference(newF.ForeignKey.References); err == nil {
				// Skipped when the column already has a foreign key to that table.
				fks = append(fks, fmt.Sprintf(`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE contype = 'f' AND conrelid = %[1]s::regclass AND confrelid = %[2]s::regclass AND conkey = ARRAY[(SELECT attnum FROM pg_attribute WHERE attrelid = %[1]s::regclass AND attname = %[3]s)]) THEN ALTER TABLE %[4]s ADD FOREIGN KEY (%[5]s) REFERENCES %[6]s.%[7]s(%[8]s) ON DELETE %[9]s; END IF; END $$;`,
					sqlLiteral(qual), sqlLiteral(schema+"."+refTable), sqlLiteral(col), qual, col, schema, refTable, refCol, fkOnDelete(newF.ForeignKey)))
			}
		}
	}

	if oldF.Unique != newF.Unique {
		if newF.Unique {
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ADD UNIQUE (%s);", qual, col))
		} else {
			ddl = append(ddl, dropColumnConstraints(qual, col, "u"))
		}
	}

	oldDef, newDef := defaultSQL(oldF, old), defaultSQL(newF, new)
	if oldDef != newDef {
		if newDef == "" {
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP DEFAULT;", qual, col))
		} else {
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET DEFAULT %s;", qual, col, newDef))
		}
	}
	return ddl, fks
}

func defaultSQL(f domain.Field, cfg *domain.Config) string {
	if f.Default == nil {
		return ""
	}
	return formatDefault(f.Default, effectiveType(f, cfg.Tables))
}

// --- Helpers ---
