package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/instancez/instancez/internal/adapter/http/postgrest"
	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
)

// CRUDHandler serves PostgREST-compatible table endpoints.
type CRUDHandler struct {
	cfg      *domain.Config
	configFn func() *domain.Config // live engine config, so hot reloads reach the REST layer
	db       domain.Database
	logger   *slog.Logger
	jwtKeys  *app.JWTKeyManager
	realtime *RealtimeDeps
	captures atomic.Pointer[captureNeeds]
	built    atomic.Pointer[crudSet]
}

// crudSet is the per-table handlers built from one config. It is rebuilt when
// the engine swaps in a new config (file watch or dashboard save), so new
// columns, tables and limits take effect without a restart.
type crudSet struct {
	cfg     *domain.Config
	tables  map[string]domain.Table
	byTable map[string]*tableHandlers
}

type tableHandlers struct{ list, create, upsert, update, del gin.HandlerFunc }

func NewCRUDHandler(deps ServerDeps) *CRUDHandler {
	return &CRUDHandler{
		cfg:      deps.Config,
		configFn: deps.ConfigFn,
		db:       deps.DB.Database,
		logger:   deps.Logger,
		jwtKeys:  deps.JWTKeys,
		realtime: deps.Realtime,
	}
}

// config returns the live config, or the boot config when none is wired.
func (h *CRUDHandler) config() *domain.Config {
	if h.configFn != nil {
		if c := h.configFn(); c != nil {
			return c
		}
	}
	return h.cfg
}

// current returns the handlers for the live config, rebuilding when it changed.
func (h *CRUDHandler) current() *crudSet {
	cfg := h.config()
	if s := h.built.Load(); s != nil && s.cfg == cfg {
		return s
	}
	s := &crudSet{cfg: cfg, tables: h.allTables(), byTable: make(map[string]*tableHandlers, len(cfg.Tables))}
	for name, table := range cfg.Tables {
		s.byTable[name] = &tableHandlers{
			list:   h.handleList(name, table),
			create: h.handleCreate(name, table),
			upsert: h.handleUpsert(name, table),
			update: h.handleUpdate(name, table),
			del:    h.handleDelete(name, table),
		}
	}
	h.built.Store(s)
	return s
}

// dispatch resolves the table per request so routes follow config reloads.
func (h *CRUDHandler) dispatch(pick func(*tableHandlers) gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		th, ok := h.current().byTable[c.Param("table")]
		if !ok {
			pgJSON(c, 404, "PGRST205",
				fmt.Sprintf("Could not find the table 'public.%s' in the schema cache", c.Param("table")), "", "")
			c.Abort()
			return
		}
		pick(th)(c)
	}
}

// allTables adds a public "users" stand-in when auth is on, so users.id references resolve; auth.users.id ones don't.
func (h *CRUDHandler) allTables() map[string]domain.Table {
	cfg := h.config()
	merged := make(map[string]domain.Table, len(cfg.Tables)+1)
	for k, v := range cfg.Tables {
		merged[k] = v
	}
	// If auth is enabled but tables.users isn't declared, synthesize a
	// minimal users entry so FK resolution can still find id/email.
	if _, ok := merged["users"]; !ok && cfg.Auth != nil {
		merged["users"] = domain.Table{Fields: []domain.Field{
			{Name: "id", Type: "uuid", PrimaryKey: true},
			{Name: "email", Type: "text"},
		}}
	}
	return merged
}

// Mount registers PostgREST-compatible routes at /rest/v1/<table> so that
// @supabase/supabase-js can drive instancez without a custom URL prefix.
func (h *CRUDHandler) Mount(root *gin.RouterGroup) {
	rest := root.Group("/rest/v1")
	var schemas []string
	for _, t := range h.config().Tables {
		if s := t.EffectiveSchema(); s != "public" {
			schemas = append(schemas, s)
		}
	}
	rest.Use(profileHeaderGuard(schemas...))
	rest.Use(apiKeyGuard(h.jwtKeys))
	rest.Use(h.realtimeCapture())

	// /rest/v1/rpc/:name — supabase-js .rpc() dispatch. Only rpc-kind
	// functions are reachable; everything else returns
	// PGRST202 so a typo can't silently hit a different endpoint. POST is
	// always allowed; GET is only honored for non-volatile functions,
	// matching PostgREST. Auth is required=false at middleware level so
	// anon calls still parse a token if present; per-function
	// auth_required enforcement happens inside handleRPC.
	rpc := h.handleRPC()
	rest.POST("/rpc/:name", rejectPlan, jwtAuth(h.jwtKeys, false), rangeGuard, rpc)
	rest.GET("/rpc/:name", rejectPlan, jwtAuth(h.jwtKeys, false), rangeGuard, rpc)
	// HEAD reuses the same handler so supabase-js .rpc('fn', {}, { head: true })
	// picks up Content-Range without streaming the row body. As with the CRUD
	// list path, net/http strips the body after the status + headers fly.
	rest.HEAD("/rpc/:name", rejectPlan, jwtAuth(h.jwtKeys, false), rangeGuard, rpc)

	// Tables resolve per request (see dispatch), so a config reload can add
	// tables and columns without re-mounting routes. JWT is not required at the
	// HTTP level: anon falls through with session.Role="anon" and SQL-layer
	// grants + RLS gate access. Writes refuse plans before auth.
	auth := jwtAuth(h.jwtKeys, false)
	// GET and HEAD share the list handler: net/http strips the HEAD body after
	// the status line and headers (Content-Range, Content-Type) are written.
	rest.GET("/:table", auth, h.dispatch(func(t *tableHandlers) gin.HandlerFunc { return t.list }))
	rest.HEAD("/:table", auth, h.dispatch(func(t *tableHandlers) gin.HandlerFunc { return t.list }))
	rest.POST("/:table", rejectPlan, auth, rangeGuard, h.dispatch(func(t *tableHandlers) gin.HandlerFunc { return t.create }))
	rest.PUT("/:table", rejectPlan, auth, rangeGuard, h.dispatch(func(t *tableHandlers) gin.HandlerFunc { return t.upsert }))
	rest.PATCH("/:table", rejectPlan, auth, rangeGuard, h.dispatch(func(t *tableHandlers) gin.HandlerFunc { return t.update }))
	rest.DELETE("/:table", rejectPlan, auth, rangeGuard, h.dispatch(func(t *tableHandlers) gin.HandlerFunc { return t.del }))
}

// handleList handles GET /rest/v1/<table> with PostgREST query params.
func (h *CRUDHandler) handleList(tableName string, table domain.Table) gin.HandlerFunc {
	allTbls := h.allTables()
	return func(c *gin.Context) {
		session := getSession(c)

		prefer := joinPrefer(c)
		if !enforceStrictPrefer(c, prefer) {
			return
		}

		accept := c.GetHeader("Accept")
		plan, isPlan, planErr := negotiatePlan(accept)
		if isPlan && (!isAdmin(c) || planErr != nil) {
			pgJSON(c, 406, "PGRST107", "None of these media types are available: "+accept, "", "")
			return
		}
		if isPlan {
			if err := plan.validate(); err != nil {
				pgJSON(c, 400, "22023", err.Error(), "", "")
				return
			}
		}

		// Parse query params
		qp, err := parseQueryParams(c, tableName, table, allTbls)
		if err != nil {
			writeRangeError(c, err)
			return
		}

		if qp.Offset, qp.Limit, err = intersectRange(c, qp.Offset, qp.Limit, c.Query("limit") != ""); err != nil {
			writeRangeError(c, err)
			return
		}
		qp.Limit = capLimit(qp.Limit, h.config().Server.MaxLimit)
		capEmbeds(qp.Embeds, h.config().Server.MaxLimit)

		// Build SQL
		query, args := postgrest.BuildSelectQueryFull(tableName, qp, table, allTbls)

		// Set RLS context
		reqCtx := c.Request.Context()
		ctx, cancel := h.withDBTimeout(reqCtx, prefer)
		if cancel != nil {
			defer cancel()
		}
		ctx, err = h.db.WithRLS(ctx, session)
		if err != nil {
			problemJSON(c, 500, "internal", "Failed to set RLS context")
			return
		}

		if isPlan {
			tx, err := h.db.Begin(ctx)
			if err != nil {
				problemJSON(c, 500, "internal", "Failed to start transaction")
				return
			}
			// ANALYZE runs the query, so never commit.
			defer func() { _ = tx.Rollback(ctx) }()
			applySchemaSearchPath(c, ctx, tx)
			rows, err := tx.Query(ctx, plan.explainSQL(query), args...)
			if err != nil {
				handleDBError(c, err)
				return
			}
			if plan.format == "text" {
				lines := make([]string, 0, len(rows))
				for _, r := range rows {
					lines = append(lines, fmt.Sprintf("%v", r["QUERY PLAN"]))
				}
				c.Data(200, plan.contentType(), []byte(strings.Join(lines, "\n")))
				return
			}
			var body any = []any{}
			if len(rows) > 0 {
				body = rows[0]["QUERY PLAN"]
			}
			out, err := json.Marshal(body)
			if err != nil {
				problemJSON(c, 500, "internal", "Failed to encode plan")
				return
			}
			c.Data(200, plan.contentType(), out)
			return
		}

		// Execute in transaction for RLS
		tx, err := h.db.Begin(ctx)
		if err != nil {
			problemJSON(c, 500, "internal", "Failed to start transaction")
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()

		applySchemaSearchPath(c, ctx, tx)

		rows, err := queryWireRaw(ctx, tx, query, args...)
		var decoded []map[string]any
		if err == nil && (accept == "application/geo+json" || acceptsCSV(accept)) {
			decoded, err = decodeWireRows(rows)
		}
		if err != nil {
			h.logger.Error("query error", "table", tableName, "error", err)
			handleDBError(c, err)
			return
		}

		countMode := parseCountPrefer(prefer)
		total := -1
		if countMode != "" {
			total, err = executeCount(ctx, tx, tableName, table, qp, allTbls, countMode)
			if err != nil {
				h.logger.Error("count error", "table", tableName, "error", err)
				handleDBError(c, err)
				return
			}
		}

		if err := tx.Commit(ctx); err != nil {
			problemJSON(c, 500, "internal", "Transaction commit failed")
			return
		}

		c.Header("Content-Range", contentRange(qp.Offset, len(rows), total))
		singular := wantsSingular(c)
		// supabase-js .maybeSingle() reads "0 rows" in details as data === null.
		if rejectNonSingular(c, len(rows)) {
			return
		}
		geomCol := findGeometryColumn(table)
		if accept == "application/geo+json" && geomCol == "" {
			// PostgREST's ST_AsGeoJSON fails inside the query, so these beat rangeStatus.
			if !h.hasPostGIS(ctx) {
				pgJSON(c, 404, "42883", "function st_asgeojson(record) does not exist", "",
					"No function matches the given name and argument types. You might need to add explicit type casts.")
				return
			}
			if len(rows) > 0 {
				pgJSON(c, 400, "22023", "geometry column is missing", "", "")
				return
			}
		}
		status := rangeStatus(qp.Offset, len(rows), total)
		if status == 416 {
			rangeNotSatisfiable(c, qp.Offset, total)
			return
		}

		if accept == "application/geo+json" {
			features := make([]map[string]any, 0, len(decoded))
			for _, r := range decoded {
				geom := r[geomCol]
				props := make(map[string]any, len(r)-1)
				for k, v := range r {
					if k != geomCol {
						props[k] = v
					}
				}
				features = append(features, map[string]any{
					"type":       "Feature",
					"geometry":   geom,
					"properties": props,
				})
			}
			c.JSON(status, gin.H{
				"type":     "FeatureCollection",
				"features": features,
			})
			return
		}

		if singular {
			writeWireRow(c, status, rows[0])
			return
		}

		// CSV response via Accept: text/csv.
		if acceptsCSV(accept) {
			out, err := csvRenderRows(decoded)
			if err != nil {
				problemJSON(c, 500, "internal", "CSV render failed")
				return
			}
			c.Data(status, "text/csv; charset=utf-8", out)
			return
		}

		writeWireRows(c, status, rows)
	}
}

// handleCreate handles POST /rest/v1/<table>.
func (h *CRUDHandler) handleCreate(tableName string, table domain.Table) gin.HandlerFunc {
	return func(c *gin.Context) {
		session := getSession(c)
		prefer := joinPrefer(c)
		if !enforceStrictPrefer(c, prefer) {
			return
		}

		records, err := parseRequestBody(c, table)
		if err != nil {
			return
		}

		allowedCols, err := postgrest.ParseColumnsParam(c.Query("columns"), table)
		if err != nil {
			problemJSON(c, 400, "bad_request", err.Error())
			return
		}
		records = postgrest.FilterRecordsByColumns(records, allowedCols)
		if postgrest.RecordsAllEmpty(records) {
			problemJSON(c, 400, "bad_request", "No insertable columns after applying columns= filter")
			return
		}

		fieldMap := table.FieldMap()
		for _, rec := range records {
			if unknowns := postgrest.FindUnknownFields(rec, fieldMap); len(unknowns) > 0 {
				problemJSON(c, 400, "bad_request",
					fmt.Sprintf("Unknown fields: %s", strings.Join(unknowns, ", ")))
				return
			}
		}

		ctx, tx, rollback, err := setupMutationTx(c, h.db, session)
		if err != nil {
			return
		}
		defer rollback(ctx)

		returnMode := parseReturnPrefer(prefer)
		resolution := parseResolutionPrefer(prefer)
		var results []json.RawMessage

		var pkCols []string
		defaultTarget := false
		if resolution != "" {
			customCols, err := postgrest.ParseOnConflictParam(c.Query("on_conflict"), table)
			if err != nil {
				problemJSON(c, 400, "bad_request", err.Error())
				return
			}
			if len(customCols) > 0 {
				pkCols = customCols
			} else {
				pkCols = table.PrimaryKeyColumns()
				defaultTarget = true
			}
			if len(pkCols) == 0 {
				problemJSON(c, 400, "bad_request", "Cannot upsert: table has no primary key and no on_conflict")
				return
			}
		}
		if defaultTarget {
			if pkCols, err = livePrimaryKeyOr(ctx, tx, tableName, pkCols); err != nil {
				handleDBError(c, err)
				return
			}
		}

		var query string
		var args []any
		if resolution != "" {
			query, args = postgrest.BuildBulkUpsertQuery(tableName, records, pkCols, resolution, returnMode == "representation")
		} else {
			query, args = postgrest.BuildBulkInsertQuery(tableName, records, returnMode == "representation")
		}

		var affected int
		if returnMode == "representation" {
			rows, err := queryWireRaw(ctx, tx, query, args...)
			if err != nil {
				handleDBError(c, err)
				return
			}
			results = rows
			affected = len(rows)
		} else {
			n, err := tx.Exec(ctx, query, args...)
			if err != nil {
				handleDBError(c, err)
				return
			}
			affected = int(n)
		}
		if rejectNonSingular(c, affected) {
			return
		}

		if !realtimeCommit(c, ctx, tx, parseTxPrefer(prefer)) {
			return
		}
		if parseMissingPrefer(prefer) {
			c.Header("Preference-Applied", "missing=default")
		}
		writeMutationResponse(c, 201, returnMode, results)
	}
}

// handleUpsert handles PUT /rest/v1/<table> as an upsert on the primary key.
// Body may be a single object or an array. Always uses merge semantics:
// matching rows are updated, others are inserted.
func (h *CRUDHandler) handleUpsert(tableName string, table domain.Table) gin.HandlerFunc {
	return func(c *gin.Context) {
		session := getSession(c)
		prefer := joinPrefer(c)
		if !enforceStrictPrefer(c, prefer) {
			return
		}

		records, err := parseRequestBody(c, table)
		if err != nil {
			return
		}

		pkCols := table.PrimaryKeyColumns()
		if len(pkCols) == 0 {
			problemJSON(c, 400, "bad_request", "Cannot upsert: table has no primary key")
			return
		}

		upsertFieldMap := table.FieldMap()
		for _, rec := range records {
			if unknowns := postgrest.FindUnknownFields(rec, upsertFieldMap); len(unknowns) > 0 {
				problemJSON(c, 400, "bad_request",
					fmt.Sprintf("Unknown fields: %s", strings.Join(unknowns, ", ")))
				return
			}
			// PUT semantics: each record must carry all PK columns so the
			// server can locate the target row deterministically.
			for _, pk := range pkCols {
				if _, ok := rec[pk]; !ok {
					problemJSON(c, 400, "bad_request",
						fmt.Sprintf("PUT body missing primary key column %q", pk))
					return
				}
			}
		}

		ctx, tx, rollback, err := setupMutationTx(c, h.db, session)
		if err != nil {
			return
		}
		defer rollback(ctx)

		returnMode := parseReturnPrefer(prefer)
		var results []json.RawMessage

		if pkCols, err = livePrimaryKeyOr(ctx, tx, tableName, pkCols); err != nil {
			handleDBError(c, err)
			return
		}
		query, args := postgrest.BuildBulkUpsertQuery(tableName, records, pkCols, "merge", returnMode == "representation")
		var affected int
		if returnMode == "representation" {
			rows, err := queryWireRaw(ctx, tx, query, args...)
			if err != nil {
				handleDBError(c, err)
				return
			}
			results = rows
			affected = len(rows)
		} else {
			n, err := tx.Exec(ctx, query, args...)
			if err != nil {
				handleDBError(c, err)
				return
			}
			affected = int(n)
		}
		if rejectNonSingular(c, affected) {
			return
		}

		if !realtimeCommit(c, ctx, tx, parseTxPrefer(prefer)) {
			return
		}
		if parseMissingPrefer(prefer) {
			c.Header("Preference-Applied", "missing=default")
		}
		writeMutationResponse(c, 200, returnMode, results)
	}
}

// handleUpdate handles PATCH /rest/v1/<table>.
func (h *CRUDHandler) handleUpdate(tableName string, table domain.Table) gin.HandlerFunc {
	return func(c *gin.Context) {
		session := getSession(c)

		prefer := joinPrefer(c)
		if !enforceStrictPrefer(c, prefer) {
			return
		}

		var updates map[string]any
		if err := c.ShouldBindJSON(&updates); err != nil {
			problemJSON(c, 400, "bad_request", "Invalid JSON body")
			return
		}

		if len(updates) == 0 {
			problemJSON(c, 400, "bad_request", "Empty update body")
			return
		}

		if unknowns := postgrest.FindUnknownFields(updates, table.FieldMap()); len(unknowns) > 0 {
			problemJSON(c, 400, "bad_request",
				fmt.Sprintf("Unknown fields: %s", strings.Join(unknowns, ", ")))
			return
		}

		where, err := postgrest.ParseWhere(c.Request.URL.Query(), tableName, table)
		if err != nil {
			problemJSON(c, 400, "bad_request", err.Error())
			return
		}

		ctx, tx, rollback, err := setupMutationTx(c, h.db, session)
		if err != nil {
			return
		}
		defer rollback(ctx)

		returnMode := parseReturnPrefer(prefer)
		maxAffected, hasMax := parseMaxAffectedPrefer(prefer)

		query, args := postgrest.BuildUpdateQuery(tableName, updates, where, returnMode == "representation")

		if returnMode == "representation" {
			rows, err := queryWireRaw(ctx, tx, query, args...)
			if err != nil {
				handleDBError(c, err)
				return
			}
			if hasMax && len(rows) > maxAffected {
				maxAffectedError(c, len(rows), maxAffected)
				return
			}
			if rejectNonSingular(c, len(rows)) {
				return
			}
			if !realtimeCommit(c, ctx, tx, parseTxPrefer(prefer)) {
				return
			}
			writeMutationResponse(c, 200, "representation", rows)
		} else {
			affected, err := tx.Exec(ctx, query, args...)
			if err != nil {
				handleDBError(c, err)
				return
			}
			if hasMax && int(affected) > maxAffected {
				maxAffectedError(c, int(affected), maxAffected)
				return
			}
			if rejectNonSingular(c, int(affected)) {
				return
			}
			if !realtimeCommit(c, ctx, tx, parseTxPrefer(prefer)) {
				return
			}
			if returnMode == "headers-only" {
				c.Header("Preference-Applied", "return=headers-only")
				c.Status(200)
			} else {
				c.Status(204)
			}
		}
	}
}

// handleDelete handles DELETE /rest/v1/<table>.
func (h *CRUDHandler) handleDelete(tableName string, table domain.Table) gin.HandlerFunc {
	return func(c *gin.Context) {
		session := getSession(c)

		prefer := joinPrefer(c)
		if !enforceStrictPrefer(c, prefer) {
			return
		}

		where, err := postgrest.ParseWhere(c.Request.URL.Query(), tableName, table)
		if err != nil {
			problemJSON(c, 400, "bad_request", err.Error())
			return
		}

		ctx, err := h.db.WithRLS(c.Request.Context(), session)
		if err != nil {
			problemJSON(c, 500, "internal", "Failed to set RLS context")
			return
		}

		tx, err := h.db.Begin(ctx)
		if err != nil {
			problemJSON(c, 500, "internal", "Failed to start transaction")
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		applySchemaSearchPath(c, ctx, tx)

		returnMode := parseReturnPrefer(prefer)
		maxAffected, hasMax := parseMaxAffectedPrefer(prefer)
		query, args := postgrest.BuildDeleteQuery(tableName, where, returnMode == "representation")

		if returnMode == "representation" {
			rows, err := queryWireRaw(ctx, tx, query, args...)
			if err != nil {
				handleDBError(c, err)
				return
			}
			if hasMax && len(rows) > maxAffected {
				maxAffectedError(c, len(rows), maxAffected)
				return
			}
			if rejectNonSingular(c, len(rows)) {
				return
			}
			if !realtimeCommit(c, ctx, tx, parseTxPrefer(prefer)) {
				return
			}
			writeMutationResponse(c, 200, returnMode, rows)
			return
		}

		affected, err := tx.Exec(ctx, query, args...)
		if err != nil {
			handleDBError(c, err)
			return
		}
		if hasMax && int(affected) > maxAffected {
			maxAffectedError(c, int(affected), maxAffected)
			return
		}
		if rejectNonSingular(c, int(affected)) {
			return
		}

		if !realtimeCommit(c, ctx, tx, parseTxPrefer(prefer)) {
			return
		}

		if returnMode == "headers-only" {
			c.Header("Preference-Applied", "return=headers-only")
			c.Status(200)
			return
		}
		c.Status(204)
	}
}

// contentRange mirrors PostgREST: "*" for an empty page, "*" total when uncounted (total < 0).
func contentRange(offset, n, total int) string {
	rng, tot := "*", "*"
	if n > 0 && total != 0 {
		rng = fmt.Sprintf("%d-%d", offset, offset+n-1)
	}
	if total >= 0 {
		tot = strconv.Itoa(total)
	}
	return rng + "/" + tot
}

// rangeStatus mirrors PostgREST's RangeQuery.rangeStatus; total < 0 means no count was requested.
func rangeStatus(offset, n, total int) int {
	switch {
	case total < 0:
		return 200
	case offset > total:
		return 416
	case n < total:
		return 206
	}
	return 200
}

// PostgREST's exact wording, capitalized and punctuated.
var (
	errNegativeLimit = errors.New("Limit should be greater than or equal to zero.")                                            //nolint:staticcheck
	errLowerGTUpper  = errors.New("The lower boundary must be lower than or equal to the upper boundary in the Range header.") //nolint:staticcheck
)

// intersectRange turns offset/limit and a GET Range header into a non-negative page, like PostgREST's getRanges.
func intersectRange(c *gin.Context, offset, limit int, hasLimit bool) (int, int, error) {
	lo, hi := offset, math.MaxInt
	if hasLimit {
		end := addSat(offset, limit)
		if end == 0 {
			return 0, 0, nil
		}
		if end < math.MaxInt {
			hi = max(end, math.MinInt+1) - 1
		}
	}
	lo = max(lo, 0)
	if start, end, ok := parseRangeHeader(c.GetHeader("Range")); ok && c.Request.Method == "GET" {
		if start > end {
			return 0, 0, errLowerGTUpper
		}
		lo, hi = max(lo, start), min(hi, end)
	}
	if lo > hi {
		return 0, 0, errNegativeLimit
	}
	if hi == math.MaxInt {
		return lo, postgrest.NoLimit, nil
	}
	return lo, hi - lo + 1, nil
}

// rangeGuard runs PostgREST's getRanges checks, which apply to every request, before the handler.
func rangeGuard(c *gin.Context) {
	limit, limitErr := strconv.Atoi(c.Query("limit"))
	offset, _ := strconv.Atoi(c.Query("offset"))
	lo, n, err := intersectRange(c, offset, limit, limitErr == nil)
	switch {
	case err != nil:
		writeRangeError(c, err)
	case c.Request.Method == "PUT" && (lo != 0 || n != postgrest.NoLimit):
		pgJSON(c, 400, "PGRST114", "limit/offset querystring parameters are not allowed for PUT", "", "")
	default:
		return
	}
	c.Abort()
}

// hasPostGIS reports whether ST_AsGeoJSON exists; a failed probe counts as absent.
func (h *CRUDHandler) hasPostGIS(ctx context.Context) bool {
	row, err := h.db.QueryRow(ctx, "SELECT 1 FROM pg_extension WHERE extname = 'postgis'")
	return err == nil && row != nil
}

func addSat(a, b int) int {
	s := a + b
	switch {
	case b > 0 && s < a:
		return math.MaxInt
	case b < 0 && s > a:
		return math.MinInt
	}
	return s
}

func writeRangeError(c *gin.Context, err error) {
	var amb *postgrest.AmbiguousEmbedError
	if errors.As(err, &amb) {
		c.JSON(300, gin.H{"code": "PGRST201", "message": amb.Error(), "details": amb.Details, "hint": amb.Hint()})
		return
	}
	if errors.Is(err, errNegativeLimit) || errors.Is(err, errLowerGTUpper) {
		pgJSON(c, 416, "PGRST103", "Requested range not satisfiable", err.Error(), "")
		return
	}
	problemJSON(c, 400, "bad_request", err.Error())
}

func rangeNotSatisfiable(c *gin.Context, offset, total int) {
	pgJSON(c, 416, "PGRST103", "Requested range not satisfiable",
		fmt.Sprintf("An offset of %d was requested, but there are only %d rows.", offset, total), "")
}

// executeCount counts the rows the list query matches, ignoring GROUP BY and HAVING as PostgREST does.
func executeCount(ctx context.Context, tx domain.Tx, tableName string, table domain.Table, qp *QueryParams, allTbls map[string]domain.Table, mode string) (int, error) {
	if mode == "estimated" && plainScan(qp) {
		return queryCount(ctx, tx, "SELECT reltuples::bigint AS count FROM pg_class WHERE oid = to_regclass($1)", table.EffectiveSchema()+"."+tableName)
	}
	unpaged := *qp
	unpaged.Limit, unpaged.Offset, unpaged.Order = postgrest.NoLimit, 0, nil
	if slices.ContainsFunc(qp.Select, postgrest.IsAggSelectEntry) {
		unpaged.Select, unpaged.Having = nil, nil
	}
	inner, args := postgrest.BuildSelectQueryFull(tableName, &unpaged, table, allTbls)
	switch mode {
	case "exact":
		return queryCount(ctx, tx, "SELECT COUNT(*) AS count FROM ("+inner+") AS _count", args...)
	case "planned", "estimated":
		// nosemgrep -- inner comes from BuildSelectQueryFull, whose identifiers are validated and whose values are bound as args
		rows, err := tx.Query(ctx, "EXPLAIN "+inner, args...)
		if err != nil {
			return -1, err
		}
		return planRows(rows), nil
	}
	return -1, nil
}

// plainScan reports whether the query reads the whole table with no filter, join or grouping.
func plainScan(qp *QueryParams) bool {
	if qp.Where != nil || qp.Having != nil || len(qp.Embeds) > 0 {
		return false
	}
	for _, s := range qp.Select {
		if postgrest.IsAggSelectEntry(s) {
			return false
		}
	}
	return true
}

func queryCount(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) (map[string]any, error)
}, sql string, args ...any) (int, error) {
	// nosemgrep -- callers only pass constant query text built from validated identifiers; values are bound args
	row, err := q.QueryRow(ctx, sql, args...)
	if err != nil {
		return -1, err
	}
	switch n := row["count"].(type) {
	case int64:
		return int(n), nil
	case float64:
		return int(n), nil
	}
	return -1, nil
}

// planRows reads the top plan node's rows= estimate from text EXPLAIN output.
func planRows(rows []map[string]any) int {
	if len(rows) == 0 {
		return -1
	}
	for _, v := range rows[0] {
		plan, ok := v.(string)
		if !ok {
			continue
		}
		if idx := strings.Index(plan, "rows="); idx != -1 {
			numStr := plan[idx+5:]
			if end := strings.IndexAny(numStr, " )"); end != -1 {
				numStr = numStr[:end]
			}
			if n, err := strconv.Atoi(numStr); err == nil {
				return n
			}
		}
	}
	return -1
}

// joinPrefer concatenates all Prefer header values on the request into a
// single comma-separated string. RFC 7240 allows both multi-header form
// ("Prefer: a" + "Prefer: b") and comma-joined form ("Prefer: a, b");
// gin's c.GetHeader only returns the first value, which loses directives
// from clients like postgrest-js/go that emit one header per preference.
func joinPrefer(c *gin.Context) string {
	return strings.Join(c.Request.Header.Values("Prefer"), ",")
}

func findPreferDirective(prefer, key string) (string, bool) {
	prefix := key + "="
	for _, part := range strings.Split(prefer, ",") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, prefix) {
			return strings.TrimPrefix(part, prefix), true
		}
	}
	return "", false
}

func parseReturnPrefer(prefer string) string {
	if v, ok := findPreferDirective(prefer, "return"); ok {
		return v
	}
	return "minimal"
}

// finishTx commits or (on Prefer: tx=rollback) rolls back the transaction.
// Returns true when the caller should proceed to write the normal response
// and false when an error has already been written.
func finishTx(c *gin.Context, tx domain.Tx, ctx context.Context, txMode string) bool {
	if txMode == "rollback" {
		_ = tx.Rollback(ctx)
		return true
	}
	if err := tx.Commit(ctx); err != nil {
		problemJSON(c, 500, "internal", "Transaction commit failed")
		return false
	}
	return true
}

// parseTxPrefer extracts the transaction disposition from a Prefer header.
// Returns "rollback" or "commit" if a recognized tx= directive is present,
// otherwise "". Callers use "rollback" to execute a dry-run: the query is
// issued but its effects are discarded on transaction rollback.
func parseTxPrefer(prefer string) string {
	if v, ok := findPreferDirective(prefer, "tx"); ok && (v == "rollback" || v == "commit") {
		return v
	}
	return ""
}

// parseMaxAffectedPrefer extracts `max-affected=N` from a Prefer header.
// Returns (n, true) on a well-formed positive integer; (0, false) otherwise.
// Callers use this to abort PATCH/DELETE that would affect more than N rows
// (PostgREST 13 guard against accidentally broad mutations).
// maxAffectedError writes the PostgREST error for a mutation that affected
// more rows than `Prefer: max-affected=N` permitted. The surrounding tx is
// rolled back by the deferred tx.Rollback in the caller.
func maxAffectedError(c *gin.Context, affected, limit int) {
	pgJSON(c, 400, "PGRST124",
		"Query result exceeds max-affected preference constraint",
		fmt.Sprintf("The query affects %d rows, exceeding the max-affected=%d limit", affected, limit),
		"")
}

func parseMaxAffectedPrefer(prefer string) (int, bool) {
	raw, ok := findPreferDirective(prefer, "max-affected")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// parseHandlingPrefer extracts `handling=lenient` or `handling=strict` from
// a Prefer header. Defaults to "lenient" (PostgREST's default). In strict
// mode the server rejects any Prefer directive it does not recognize with
// a PGRST122 error; enforceStrictPrefer performs that check.
func parseHandlingPrefer(prefer string) string {
	if v, ok := findPreferDirective(prefer, "handling"); ok && (v == "strict" || v == "lenient") {
		return v
	}
	return "lenient"
}

// knownPreferDirectives lists every Prefer token Instancez recognizes.
// In handling=strict mode we reject any incoming directive not in this set.
var knownPreferDirectives = map[string]bool{
	"return":       true,
	"count":        true,
	"resolution":   true,
	"tx":           true,
	"missing":      true,
	"max-affected": true,
	"handling":     true,
	"params":       true,
}

// enforceStrictPrefer checks every directive in the Prefer header when
// handling=strict is set and writes a PGRST122 error for the first unknown
// token. Returns false when the request has been aborted.
func enforceStrictPrefer(c *gin.Context, prefer string) bool {
	if parseHandlingPrefer(prefer) != "strict" {
		return true
	}
	for _, part := range strings.Split(prefer, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key := part
		if eq := strings.Index(part, "="); eq != -1 {
			key = part[:eq]
		}
		if !knownPreferDirectives[key] {
			pgJSON(c, 400, "PGRST122",
				"Invalid preference",
				fmt.Sprintf("Unknown Prefer directive %q under handling=strict", part),
				"")
			return false
		}
	}
	return true
}

func parseCountPrefer(prefer string) string {
	v, _ := findPreferDirective(prefer, "count")
	return v
}

// parseMissingPrefer extracts `missing=default` from a Prefer header.
// Returns true when the client explicitly asked for the default-substitution
// behavior for omitted columns on bulk insert. Instancez already emits
// DEFAULT for missing keys unconditionally (see renderRowTuples), so this
// is only used to echo Preference-Applied for clients that probe for it.
func parseMissingPrefer(prefer string) bool {
	v, ok := findPreferDirective(prefer, "missing")
	return ok && v == "default"
}

// handleDBError maps Postgres errors to PostgREST-compatible HTTP errors.
// When the underlying error is a *pgconn.PgError we forward the real SQLSTATE
// code plus the detail/hint fields; otherwise we fall back to substring
// matching on the error message for wrapped/non-pgx drivers.
func handleDBError(c *gin.Context, err error) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		status := pgErrorStatus(pgErr)
		// RLS policy violations surface as various SQLSTATEs depending on
		// Postgres version; catch the common phrases too.
		if strings.Contains(pgErr.Message, "row-level security") ||
			strings.Contains(pgErr.Message, "new row violates") {
			status = 403
		}
		hint := pgErr.Hint
		if hint == "" {
			hint = suggestHintForPgError(pgErr)
		}
		pgJSON(c, status, pgErr.Code, pgErr.Message, pgErr.Detail, hint)
		return
	}

	errStr := err.Error()
	switch {
	case strings.Contains(errStr, "unique") || strings.Contains(errStr, "duplicate key"):
		pgJSON(c, 409, "23505", errStr, "", "")
	case strings.Contains(errStr, "foreign key"):
		pgJSON(c, 409, "23503", errStr, "", "")
	case strings.Contains(errStr, "violates check"):
		pgJSON(c, 400, "23514", errStr, "", "")
	case strings.Contains(errStr, "not-null constraint"):
		pgJSON(c, 400, "23502", errStr, "", "")
	case strings.Contains(errStr, "row-level security") || strings.Contains(errStr, "new row violates"):
		pgJSON(c, 403, "42501", "Access denied by row-level security policy", "", "")
	case strings.Contains(errStr, "permission denied"):
		pgJSON(c, 403, "42501", errStr, "", "")
	case strings.Contains(errStr, "value too long"):
		pgJSON(c, 400, "22001", errStr, "", "")
	case strings.Contains(errStr, "invalid input syntax"):
		pgJSON(c, 400, "22P02", errStr, "", "Check that the value matches the expected column type")
	case strings.Contains(errStr, "cannot find encode plan"):
		// pgx rejects the value before it hits Postgres (no SQLSTATE), e.g. a
		// nested object like {"not":false} for a scalar column. Bad input, 400.
		pgJSON(c, 400, "22P02", "Invalid value for column type", errStr,
			"Column values must be scalars matching the column type; filter operators like {\"not\":...} go in the query string, not the body")
	default:
		pgJSON(c, 500, "XX000", "Database error", errStr, "")
	}
}

// pgErrorStatus mirrors PostgREST's pgErrorStatus (v13); unknown codes are 400.
func pgErrorStatus(e *pgconn.PgError) int {
	if len(e.Code) < 2 {
		return 400
	}
	switch e.Code {
	case "23503", "23505":
		return 409
	case "25006":
		return 405
	case "21000":
		if strings.HasSuffix(e.Message, "requires a WHERE clause") {
			return 400
		}
		return 500
	case "53400", "42P17":
		return 500
	case "57P01":
		return 503
	case "P0001":
		return 400
	case "42883", "42P01":
		return 404
	case "42501":
		return 403
	}
	if strings.HasPrefix(e.Code, "PT") {
		if n, err := strconv.Atoi(e.Code[2:]); err == nil && n >= 100 && n <= 599 {
			return n
		}
		return 500
	}
	switch e.Code[:2] {
	case "08", "53":
		return 503
	case "0L", "0P", "28":
		return 403
	case "09", "25", "2D", "38", "39", "3B", "40", "54", "55", "57", "58", "F0", "HV", "P0", "XX":
		return 500
	}
	return 400
}

// suggestHintForPgError generates a hint string for common Postgres errors
// when the database itself didn't provide one. This helps API consumers
// understand what went wrong without having to look up SQLSTATE codes.
func suggestHintForPgError(pgErr *pgconn.PgError) string {
	switch pgErr.Code {
	case "23505":
		if pgErr.ConstraintName != "" {
			return fmt.Sprintf("A record with the same value already exists (constraint: %s)", pgErr.ConstraintName)
		}
		return "A record with the same value already exists"
	case "23503":
		if pgErr.ConstraintName != "" {
			return fmt.Sprintf("The referenced record does not exist (constraint: %s)", pgErr.ConstraintName)
		}
		return "The referenced record does not exist"
	case "23502":
		if pgErr.ColumnName != "" {
			return fmt.Sprintf("Column %q cannot be null", pgErr.ColumnName)
		}
		return "A required column is missing or null"
	case "23514":
		if pgErr.ConstraintName != "" {
			return fmt.Sprintf("The value violates a check constraint (constraint: %s)", pgErr.ConstraintName)
		}
		return "The value does not satisfy a check constraint"
	case "42703":
		if pgErr.ColumnName != "" {
			return fmt.Sprintf("Column %q does not exist on this table", pgErr.ColumnName)
		}
		return "The specified column does not exist"
	case "42P01":
		return "The specified table does not exist in the schema"
	case "22P02":
		return "Check that the value matches the expected column type"
	case "22001":
		return "The value is too long for this column"
	case "P0001":
		return "A server-side function raised an error"
	}
	return ""
}

// --- SQL Query Building ---

// Type aliases so the rest of this package can reference them without the
// postgrest. prefix while we complete the migration.
type Embed = postgrest.Embed
type QueryParams = postgrest.QueryParams
type Filter = postgrest.Filter
type OrderClause = postgrest.OrderClause

func parseQueryParams(c *gin.Context, tableName string, table domain.Table, allTables map[string]domain.Table) (*QueryParams, error) {
	qp := &QueryParams{Limit: postgrest.NoLimit}

	// Parse select
	if sel := c.Query("select"); sel != "" {
		qp.Select = postgrest.ParseSelectParam(sel)
		if err := postgrest.CheckStarWithAggregate(qp.Select); err != nil {
			return nil, err
		}
		for _, s := range qp.Select {
			if strings.Contains(s, "(") && !postgrest.IsAggSelectEntry(s) {
				continue // embed — validated in ResolveEmbeds
			}
			item := postgrest.ParseSelectItem(s)
			if err := postgrest.ValidateSelectItem(table, item); err != nil {
				return nil, fmt.Errorf("invalid select: %w", err)
			}
		}
	}

	// Resolve embed specs now so later parsing can route embed-scoped query
	// parameters (<embed>.col=op.val, <embed>.order, <embed>.limit).
	if allTables != nil {
		var embedParams []string
		for _, s := range qp.Select {
			if strings.Contains(s, "(") && !postgrest.IsAggSelectEntry(s) {
				embedParams = append(embedParams, s)
			}
		}
		if len(embedParams) > 0 {
			resolved, err := postgrest.ResolveEmbeds(tableName, table, embedParams, allTables)
			if err != nil {
				return nil, fmt.Errorf("invalid embed: %w", err)
			}
			qp.Embeds = resolved
		}
	}
	embedByName := map[string]*postgrest.Embed{}
	for i := range qp.Embeds {
		embedByName[qp.Embeds[i].OutputKey()] = &qp.Embeds[i]
	}

	// Parse order. Format per PostgREST: col[.asc|.desc][.nullsfirst|.nullslast].
	// Select-list aliases (including aggregate default keys) are resolved
	// first so `order=count.desc` works against `select=...,id.count()`.
	if order := c.Query("order"); order != "" {
		clauses, err := postgrest.ParseOrderValueWithSelect(order, table, qp.Select)
		if err != nil {
			return nil, fmt.Errorf("invalid order: %w", err)
		}
		qp.Order = clauses
	}

	// Parse limit
	if l := c.Query("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil {
			return nil, fmt.Errorf("invalid limit: %s", l)
		}
		qp.Limit = n
	}

	// Parse offset
	if o := c.Query("offset"); o != "" {
		n, err := strconv.Atoi(o)
		if err != nil {
			return nil, fmt.Errorf("invalid offset: %s", o)
		}
		qp.Offset = n
	}

	// Parse embed-scoped params (<embed>.col=op.val, <embed>.order, <embed>.limit)
	// before the outer WHERE parse so those keys don't get routed to the
	// outer filter.
	if len(embedByName) > 0 {
		if err := postgrest.ParseEmbedScopedParams(c.Request.URL.Query(), embedByName, allTables); err != nil {
			return nil, err
		}
	}
	skipPrefixes := make(map[string]bool, len(embedByName))
	for name := range embedByName {
		skipPrefixes[name] = true
	}

	// Parse filters (including or/and/not logic trees)
	where, err := postgrest.ParseWhereSkip(c.Request.URL.Query(), tableName, table, skipPrefixes)
	if err != nil {
		return nil, err
	}
	qp.Where = where

	// Parse HAVING. Format mirrors filter syntax but conditions must reference
	// aggregate aliases or columns that will appear in GROUP BY. The having
	// parameter uses the same col.op.value syntax as filters:
	//   ?having=count.gt.5
	//   ?having=sum.gte.100
	if havingRaw := c.Query("having"); havingRaw != "" {
		havingNode, err := postgrest.ParseHavingParam(havingRaw, tableName, table, qp.Select)
		if err != nil {
			return nil, fmt.Errorf("invalid having: %w", err)
		}
		qp.Having = havingNode
	}

	return qp, nil
}

// identRe matches a safe SQL identifier (alias or cast type). Casts are
// interpolated directly into SQL, so we refuse anything outside alnum/_.
// Kept here (duplicated from postgrest package) because rpc_handler.go
// references it directly within the same package.
var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// capLimit applies server.max_limit (PostgREST db-max-rows); maxRows <= 0 disables it.
func capLimit(limit, maxRows int) int {
	if maxRows > 0 && (limit < 0 || limit > maxRows) {
		return maxRows
	}
	return limit
}

// capEmbeds caps top-level has-many embeds the same way PostgREST caps every read node.
func capEmbeds(embeds []postgrest.Embed, maxRows int) {
	if maxRows <= 0 {
		return
	}
	for i := range embeds {
		if e := &embeds[i]; e.IsReverse && (e.Limit == nil || *e.Limit > maxRows) {
			e.Limit = &maxRows
		}
	}
}

// parseRangeHeader matches PostgREST's ^([0-9]+)-([0-9]*)$; an empty end is unbounded.
func parseRangeHeader(h string) (start, end int, ok bool) {
	lo, hi, found := strings.Cut(strings.TrimSpace(h), "-")
	if !found || !isDigits(lo) || (hi != "" && !isDigits(hi)) {
		return 0, 0, false
	}
	start, end = clampAtoi(lo), math.MaxInt
	if hi != "" {
		end = clampAtoi(hi)
	}
	return start, end, true
}

func isDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// clampAtoi parses a digit string, saturating at math.MaxInt like PostgREST's unbounded Integer.
func clampAtoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return math.MaxInt
	}
	return n
}

// parseResolutionPrefer extracts "merge" or "ignore" from a Prefer header.
func parseResolutionPrefer(prefer string) string {
	for _, part := range strings.Split(prefer, ",") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "resolution=") {
			v := strings.TrimPrefix(part, "resolution=")
			switch v {
			case "merge-duplicates":
				return "merge"
			case "ignore-duplicates":
				return "ignore"
			}
		}
	}
	return ""
}

// dbTimeout returns server.timeouts.db_query, lowered (never raised) by Prefer: statement-timeout=<ms>.
func dbTimeout(cfgVal, prefer string) time.Duration {
	cfgTimeout, _ := time.ParseDuration(cfgVal)
	cfgTimeout = max(cfgTimeout, 0)
	if val, ok := findPreferDirective(prefer, "statement-timeout"); ok {
		if ms, err := strconv.ParseInt(val, 10, 64); err == nil && ms > 0 {
			if cfgTimeout > 0 && ms >= cfgTimeout.Milliseconds() {
				return cfgTimeout
			}
			if ms <= math.MaxInt64/int64(time.Millisecond) {
				return time.Duration(ms) * time.Millisecond
			}
		}
	}
	return cfgTimeout
}

// withDBTimeout also bounds pool acquire and Begin for list reads.
func (h *CRUDHandler) withDBTimeout(ctx context.Context, prefer string) (context.Context, context.CancelFunc) {
	if d := dbTimeout(h.config().Server.Timeouts.DBQuery, prefer); d > 0 {
		return context.WithTimeout(ctx, d)
	}
	return ctx, nil
}

func findGeometryColumn(table domain.Table) string {
	for _, f := range table.Fields {
		t := strings.ToLower(f.Type)
		if t == "geometry" || t == "geography" || strings.HasPrefix(t, "geometry(") || strings.HasPrefix(t, "geography(") {
			return f.Name
		}
	}
	return ""
}

// livePrimaryKeyOr returns the primary key Postgres has, or fallback when the table has none.
func livePrimaryKeyOr(ctx context.Context, tx domain.Tx, tableName string, fallback []string) ([]string, error) {
	live, err := app.LivePrimaryKey(ctx, tx, tableName)
	if err != nil {
		return nil, err
	}
	if len(live) == 0 {
		return fallback, nil
	}
	return live, nil
}

// setupMutationTx creates an RLS context and begins a transaction.
// On failure it writes a problemJSON to c and returns non-nil error. Callers must return immediately.
func setupMutationTx(c *gin.Context, db domain.Database, session domain.Session) (context.Context, domain.Tx, func(context.Context), error) {
	noop := func(context.Context) {}
	ctx, err := db.WithRLS(c.Request.Context(), session)
	if err != nil {
		problemJSON(c, 500, "internal", "Failed to set RLS context")
		return nil, nil, noop, err
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		problemJSON(c, 500, "internal", "Failed to start transaction")
		return nil, nil, noop, err
	}
	applySchemaSearchPath(c, ctx, tx)
	return ctx, tx, func(ctx context.Context) { _ = tx.Rollback(ctx) }, nil
}

// applySchemaSearchPath switches the transaction's search_path when the
// request carried a Content-Profile/Accept-Profile header naming a
// non-public schema (see profileHeaderGuard). Both the read path (handleList)
// and every write path (via setupMutationTx) must call this — a request
// against a non-public-schema table only resolves correctly if the schema
// selected by the header actually applies to the transaction doing the work.
func applySchemaSearchPath(c *gin.Context, ctx context.Context, tx domain.Tx) {
	schema, _ := c.Get("_schema")
	if schema == nil {
		return
	}
	if s, ok := schema.(string); ok && s != "" && s != "public" {
		_, _ = tx.Exec(ctx, fmt.Sprintf("SET LOCAL search_path TO %s, public", s))
	}
}

// wantsSingular reports whether the highest-priority Accept type is the singular-object one.
func wantsSingular(c *gin.Context) bool {
	best, bestQ := "", -1.0
	for _, part := range splitUnquoted(c.GetHeader("Accept"), ',') {
		mt, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		q := 1.0
		if v, ok := params["q"]; ok {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(f) || f > 1 {
				continue
			}
			q = f
		}
		if q <= 0 {
			continue
		}
		if q > bestQ {
			best, bestQ = mt, q
		}
	}
	return best == "application/vnd.pgrst.object+json"
}

// rejectNonSingular writes a 406 when one object was requested but n != 1; callers must not commit.
func rejectNonSingular(c *gin.Context, n int) bool {
	if !wantsSingular(c) || n == 1 {
		return false
	}
	pgJSON(c, 406, "PGRST116",
		"JSON object requested, multiple (or no) rows returned",
		fmt.Sprintf("The result contains %d rows", n), "")
	return true
}

// writeMutationResponse writes the HTTP response for a mutation.
// status is 201 for create, 200 for upsert/update.
func writeMutationResponse(c *gin.Context, status int, returnMode string, results []json.RawMessage) {
	switch returnMode {
	case "representation":
		if wantsSingular(c) && len(results) == 1 {
			writeWireRow(c, status, results[0])
		} else {
			writeWireRows(c, status, results)
		}
	case "headers-only":
		c.Header("Preference-Applied", "return=headers-only")
		c.Status(status)
	default:
		c.Status(status)
	}
}

// parseRequestBody parses POST/PUT body as records (CSV, JSON array, or single JSON object).
// On failure it writes a problemJSON response and returns nil, err. Callers must return on non-nil err.
func parseRequestBody(c *gin.Context, table domain.Table) ([]map[string]any, error) {
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		problemJSON(c, 400, "bad_request", "Cannot read request body")
		return nil, err
	}
	var records []map[string]any
	if contentTypeIsCSV(c.GetHeader("Content-Type")) {
		records, err = postgrest.CsvReadRecords(body)
		if err != nil {
			problemJSON(c, 400, "bad_request", err.Error())
			return nil, err
		}
		records = postgrest.CsvCoerceRecords(records, table)
	} else {
		trimmed := strings.TrimSpace(string(body))
		if strings.HasPrefix(trimmed, "[") {
			if err := json.Unmarshal(body, &records); err != nil {
				problemJSON(c, 400, "bad_request", "Invalid JSON array")
				return nil, err
			}
		} else {
			var single map[string]any
			if err := json.Unmarshal(body, &single); err != nil {
				problemJSON(c, 400, "bad_request", "Invalid JSON")
				return nil, err
			}
			records = []map[string]any{single}
		}
	}
	if len(records) == 0 {
		problemJSON(c, 400, "bad_request", "Empty request body")
		return nil, fmt.Errorf("empty body")
	}
	return records, nil
}
