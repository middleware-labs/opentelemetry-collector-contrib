// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package postgresqlreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/postgresqlreceiver"

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/lib/pq"
	"go.opentelemetry.io/collector/config/confignet"
	"go.opentelemetry.io/collector/config/configtls"
	"go.opentelemetry.io/collector/featuregate"
	"go.opentelemetry.io/otel/propagation"
	semconv "go.opentelemetry.io/otel/semconv/v1.38.0"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/multierr"
	"go.uber.org/zap"

	"github.com/open-telemetry/opentelemetry-collector-contrib/internal/sqlquery"
)

// explainableStatements is an allowlist of SQL statement types that can be EXPLAIN'd.
// Matches Datadog's SUPPORTED_EXPLAIN_STATEMENTS approach.
var explainableStatements = map[string]struct{}{
	"select": {},
	"table":  {},
	"delete": {},
	"insert": {},
	"update": {},
	"with":   {},
}

// leadingSetPattern strips leading SET commands (with optional block comments)
// before the real statement. Matches Datadog's trim_leading_set_stmts.
var leadingSetPattern = regexp.MustCompile(`(?i)^(?:\s*(?:/\*.*?\*/\s*)?SET\b(?:[^';]|'[^']*')+;\s*)+`)

// paramPlaceholderPattern matches $N parameter placeholders.
var paramPlaceholderPattern = regexp.MustCompile(`\$\d+`)

// isParameterizedQuery returns true if the query contains $N placeholders (e.g. $1, $2).
func isParameterizedQuery(query string) bool {
	return paramPlaceholderPattern.MatchString(query)
}

// canExplainQuery determines whether a query is safe and meaningful to EXPLAIN.
// Returns false for utility commands (SHOW, SET, VACUUM, etc.), our own collector
// queries, and recursive EXPLAINs. Inspired by Datadog's _can_explain_statement
// and pganalyze's IsUtilityStmt filtering.
func canExplainQuery(query string) bool {
	if strings.Contains(query, "otel-collector-ignore") {
		return false
	}

	trimmed := leadingSetPattern.ReplaceAllString(query, "")
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" {
		return false
	}

	firstWord := strings.ToLower(strings.SplitN(trimmed, " ", 2)[0])
	// Also handle parenthesized CTEs like "(WITH ..."
	firstWord = strings.TrimLeft(firstWord, "(")

	_, ok := explainableStatements[firstWord]
	return ok
}

// isPrepareTypeOrPlanningError returns true for PREPARE failures caused by type inference,
// planning, or syntax issues in complex parameterized queries. These are non-fatal:
// we skip explain for that query instead of failing the scrape.
func isPrepareTypeOrPlanningError(errStr string) bool {
	return strings.Contains(errStr, "operator does not exist") ||
		strings.Contains(errStr, "could not determine data type") ||
		strings.Contains(errStr, "cannot determine type of parameter") ||
		strings.Contains(errStr, "syntax error")
}

// isExplainPermissionError returns true when the monitoring user lacks SELECT
// privilege on a table referenced by the query. EXPLAIN (and PREPARE) checks
// table ACLs even though no rows are read. This is a permanent, expected
// condition when the collector user is not a superuser — we skip explain
// silently rather than emitting a noisy warning on every plan-cache refresh.
func isExplainPermissionError(errStr string) bool {
	return strings.Contains(errStr, "permission denied for table") ||
		strings.Contains(errStr, "permission denied for relation") ||
		strings.Contains(errStr, "permission denied for schema") ||
		strings.Contains(errStr, "permission denied for sequence")
}

// sqlCommentPattern matches both block (/* ... */) and line (-- ...) SQL comments.
//
// Every alternative begins with a literal two-byte marker, and hasCommentMarker
// in query_log_rows.go relies on exactly that: it skips this regex entirely for
// text containing neither "/*" nor "--". Widening this pattern to a form that
// can match without one of those markers - a dollar-quoted or nested-comment
// syntax, say - silently breaks that guard. TestCommentPrefilterMatchesRegex
// asserts the two agree, so update the guard and that test together.
var sqlCommentPattern = regexp.MustCompile(`/\*.*?\*/|--[^\n]*`)
var traceparentInCommentPattern = regexp.MustCompile(`(?i)\btraceparent\s*=\s*['"]?([^'" ]+)['"]?`)

// extractSQLComments returns all comments found in the raw SQL string,
// with leading/trailing whitespace and comment delimiters stripped.
func extractSQLComments(rawSQL string) []string {
	matches := sqlCommentPattern.FindAllString(rawSQL, -1)
	if len(matches) == 0 {
		return nil
	}
	comments := make([]string, 0, len(matches))
	for _, m := range matches {
		var c string
		if strings.HasPrefix(m, "/*") {
			c = strings.TrimSpace(m[2 : len(m)-2])
		} else {
			c = strings.TrimSpace(m[2:])
		}
		if c != "" {
			comments = append(comments, c)
		}
	}
	return comments
}

// extractTraceparentValue returns a traceparent candidate from a comment.
// Supports:
// - raw value: "00-<traceid>-<spanid>-<flags>"
// - keyed form: "traceparent=00-..." or "traceparent='00-...'"
func extractTraceparentValue(comment string) string {
	c := strings.TrimSpace(comment)
	if c == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(c), "00-") {
		return c
	}
	m := traceparentInCommentPattern.FindStringSubmatch(c)
	if len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

const (
	lagMetricsInSecondsFeatureGateID = "postgresqlreceiver.preciselagmetrics"
	querySampleTraceContextKey       = "_otel_trace_context"
)

var preciseLagMetricsFg = featuregate.GlobalRegistry().MustRegister(
	lagMetricsInSecondsFeatureGateID,
	featuregate.StageBeta,
	featuregate.WithRegisterDescription("Metric `postgresql.wal.lag` is replaced by more precise `postgresql.wal.delay`."),
	featuregate.WithRegisterFromVersion("0.89.0"),
)

// databaseName is a name that refers to a database so that it can be uniquely referred to later
// i.e. database1
type databaseName string

// tableIdentifier is an identifier that contains both the database and table separated by a "|"
// i.e. database1|table2
type tableIdentifier string

// indexIdentifier is a unique string that identifies a particular index and is separated by the "|" character
type indexIdentifer string

// functionIdentifier is a unique string that identifies a particular function and is separated by the "|" character
type functionIdentifer string

// errNoLastArchive is an error that occurs when there is no previous wal archive, so there is no way to compute the
// last archived point
var errNoLastArchive = errors.New("no last archive found, not able to calculate oldest WAL age")

type client interface {
	Close() error
	getDatabaseStats(ctx context.Context, sel databaseSelection) (map[databaseName]databaseStats, error)
	getDatabaseLocks(ctx context.Context) ([]databaseLocks, error)
	getBGWriterStats(ctx context.Context) (*bgStat, error)
	getBackends(ctx context.Context, sel databaseSelection) (map[databaseName]int64, error)
	getDatabaseSize(ctx context.Context, sel databaseSelection) (map[databaseName]int64, error)
	getDatabaseTableMetrics(ctx context.Context, db string) (map[tableIdentifier]tableStats, error)
	getBlocksReadByTable(ctx context.Context, db string) (map[tableIdentifier]tableIOStats, error)
	getReplicationStats(ctx context.Context) ([]replicationStats, error)
	getLatestWalAgeSeconds(ctx context.Context) (int64, error)
	getMaxConnections(ctx context.Context) (int64, error)
	getReplicaState(ctx context.Context) (*replicaState, error)
	getReplicationSlots(ctx context.Context) ([]replicationSlot, error)
	getTransactionIDAges(ctx context.Context) (map[databaseName]int64, error)
	getIndexStats(ctx context.Context, database string) (map[indexIdentifer]indexStat, error)
	getFunctionStats(ctx context.Context, database string) (map[functionIdentifer]functionStat, error)
	getActiveConnections(ctx context.Context) (int64, error)
	listDatabases(ctx context.Context) ([]string, error)
	getVersion(ctx context.Context) (string, error)
	getQuerySamples(ctx context.Context, limit int64, newestQueryTimestamp float64, sel databaseSelection, logger *zap.Logger) ([]map[string]any, float64, error)
	getTopQuery(ctx context.Context, limit int64, sel databaseSelection, logger *zap.Logger) ([]topQueryStatRow, error)
	explainQuery(query, queryID string, logger *zap.Logger) (string, error)
	getRowStats(ctx context.Context) ([]RowStats, error)
	getQueryStats(ctx context.Context, sel databaseSelection) ([]queryStats, error)
	getQueryStatsMax(ctx context.Context) (int, error)
	getQueryTexts(ctx context.Context, keys []queryStatsKey) (map[queryStatsKey]string, error)
	getBufferHit(ctx context.Context, sel databaseSelection) ([]BufferHit, error)
	getVersionString(ctx context.Context) (string, error)
	getTableBloatStats(ctx context.Context, db string) (map[tableIdentifier]tableBloatStats, error)
	getIndexBloatStats(ctx context.Context, db string) (map[indexIdentifer]indexBloatStats, error)
	getWALStats(ctx context.Context) (int64, int64, error)
	getTransactionsStats(ctx context.Context) (float64, float64, error)
	getConnectionStats(ctx context.Context, sel databaseSelection) (map[databaseName][]connectionStat, error)
}

type postgreSQLClient struct {
	client  *IgnoredDB
	closeFn func() error

	// statementExtension resolves the installed pg_stat_statements version and
	// schema once per connection. The zero value is ready to use.
	statementExtension extensionCapabilityCache
}

// statementCapabilities returns what this connection's pg_stat_statements
// extension supports, reading the catalog on first use.
func (c *postgreSQLClient) statementCapabilities(ctx context.Context) (pgStatStatementsCapabilities, error) {
	return c.statementExtension.get(ctx, c.client)
}

// explainQuery implements client.
// For non-parameterized queries it runs EXPLAIN (FORMAT JSON) directly.
// For parameterized queries (PG12+) it uses the Datadog approach: PREPARE,
// read parameter count from pg_prepared_statements, then EXPLAIN EXECUTE with
// that many nulls, then DEALLOCATE. PG < 12 cannot use plan_cache_mode so we
// skip parameterized explain on older versions.
func (c *postgreSQLClient) explainQuery(query, queryID string, logger *zap.Logger) (string, error) {
	if !canExplainQuery(query) {
		logger.Debug("skipping explain for non-explainable statement",
			zap.String("queryID", queryID),
			zap.String("query_prefix", truncateForLog(query, 80)))
		return "", nil
	}

	ctx := context.Background()

	if !isParameterizedQuery(query) {
		return c.explainNonParameterized(ctx, query, queryID, logger)
	}

	version, vErr := c.getVersion(ctx)
	if vErr != nil {
		return "", vErr
	}
	major, pErr := parseMajorVersion(version)
	if pErr != nil || major < 12 {
		if pErr != nil {
			return "", pErr
		}
		return "", fmt.Errorf("parameterized query explain not supported on PostgreSQL %d (requires 12+)", major)
	}

	return c.explainParameterizedDatadog(ctx, query, queryID, logger)
}

// truncateForLog returns at most maxLen characters of s, appending "..." if truncated.
func truncateForLog(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// explainNonParameterized runs EXPLAIN (FORMAT JSON) on the raw query.
func (c *postgreSQLClient) explainNonParameterized(ctx context.Context, query, queryID string, logger *zap.Logger) (string, error) {
	explainSQL := "EXPLAIN (FORMAT JSON) " + query
	var plan string
	err := c.client.QueryRowContext(ctx, explainSQL).Scan(&plan)
	if err != nil {
		if isExplainPermissionError(err.Error()) {
			logger.Debug("skipping explain: monitoring user lacks table privilege",
				zap.String("queryID", queryID),
				zap.String("query_prefix", truncateForLog(query, 120)),
				zap.Error(err))
			return "", nil
		}
		logger.Warn("explain failed",
			zap.String("queryID", queryID),
			zap.String("query_prefix", truncateForLog(query, 120)),
			zap.Error(err))
		return "", err
	}
	return obfuscateSQLExecPlan(plan)
}

// explainParameterizedDatadog uses PREPARE, pg_prepared_statements for param count,
// EXPLAIN EXECUTE, then DEALLOCATE (Datadog-style). Must be called with PG >= 12.
func (c *postgreSQLClient) explainParameterizedDatadog(ctx context.Context, query, queryID string, logger *zap.Logger) (string, error) {
	normalizedQueryID := strings.ReplaceAll(queryID, "-", "_")
	prepName := "otel_" + normalizedQueryID

	conn, err := c.client.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()

	// SET plan_cache_mode so we get a generic plan (PG12+).
	_, err = conn.ExecContext(ctx, "/* otel-collector-ignore */ SET plan_cache_mode = force_generic_plan")
	if err != nil {
		return "", err
	}

	// PREPARE so we can read parameter count from pg_prepared_statements.
	prepareSQL := "/* otel-collector-ignore */ PREPARE " + prepName + " AS " + query
	_, err = conn.ExecContext(ctx, prepareSQL)
	if err != nil {
		errStr := err.Error()
		if isPrepareTypeOrPlanningError(errStr) {
			logger.Debug("skipping explain: PREPARE failed (type/planning/syntax), query too complex for generic plan",
				zap.String("queryID", queryID),
				zap.Error(err))
			return "", nil
		}
		if isExplainPermissionError(errStr) {
			logger.Debug("skipping explain: monitoring user lacks table privilege",
				zap.String("queryID", queryID),
				zap.String("query_prefix", truncateForLog(query, 120)),
				zap.Error(err))
			return "", nil
		}
		logger.Warn("PREPARE failed for explain",
			zap.String("queryID", queryID),
			zap.String("query_prefix", truncateForLog(query, 120)),
			zap.Error(err))
		return "", err
	}

	// Always deallocate on exit so we don't leak the prepared statement on the connection.
	defer func() {
		_, _ = conn.ExecContext(ctx, "/* otel-collector-ignore */ DEALLOCATE PREPARE "+prepName)
	}()

	// Get parameter count from PostgreSQL (Datadog way), not from regex.
	var paramCount int
	err = conn.QueryRowContext(ctx,
		"SELECT COALESCE(array_length(parameter_types, 1), 0) FROM pg_prepared_statements WHERE name = $1",
		prepName,
	).Scan(&paramCount)
	if err != nil {
		logger.Error("failed to read parameter count from pg_prepared_statements", zap.Error(err))
		return "", err
	}

	nulls := make([]string, paramCount)
	for i := range nulls {
		nulls[i] = "null"
	}
	nullsString := ""
	if len(nulls) > 0 {
		nullsString = "(" + strings.Join(nulls, ", ") + ")"
	}
	explainSQL := "/* otel-collector-ignore */ EXPLAIN (FORMAT JSON) EXECUTE " + prepName + nullsString

	var plan string
	err = conn.QueryRowContext(ctx, explainSQL).Scan(&plan)
	if err != nil {
		logger.Warn("EXPLAIN EXECUTE failed",
			zap.String("queryID", queryID),
			zap.Error(err))
		return "", err
	}

	return obfuscateSQLExecPlan(plan)
}

var _ client = (*postgreSQLClient)(nil)

type postgreSQLConfig struct {
	username string
	password string
	database string
	address  confignet.AddrConfig
	tls      configtls.ClientConfig
	// timeouts are applied as connection parameters in the DSN rather than as
	// SET statements after connecting. See connectionOptions for why.
	timeouts connectionTimeouts
}

// connectionTimeouts bounds what a single monitoring connection may do, so that
// a pathological query cannot hold a server backend open indefinitely and a
// lock conflict cannot stall the customer's application.
//
// These are delivered through libpq's "options" DSN parameter, which passes
// command-line options to the backend at startup, instead of by issuing SET
// after connecting. Two reasons:
//
//  1. A SET is a session mutation. Transaction poolers — notably AWS RDS Proxy
//     and PgBouncer in transaction mode — respond to session-state changes by
//     pinning the client to a backend for the rest of the session, which
//     defeats the pooling the customer is paying for. Startup options carry no
//     such penalty because they are part of establishing the session.
//  2. A SET is a round trip that must be repeated on every new physical
//     connection, and easy to omit when a pool opens a connection lazily.
//     Putting it in the DSN makes it a property of the connection itself, so
//     every connection the pool ever opens has it, with no extra round trip.
type connectionTimeouts struct {
	// statement bounds any single statement. Guards against a catalog query on
	// a very large database running unboundedly.
	statement time.Duration
	// lock bounds how long a statement waits to acquire a lock. This is the
	// value that protects the customer: it caps how long we can sit in a lock
	// queue that their queries are queued behind. It is deliberately much
	// smaller than statement.
	lock time.Duration
	// idleSession terminates a session left idle outside a transaction.
	// PostgreSQL 14+ only; ignored by older servers, which is safe because an
	// unknown GUC in startup options is an error, so it is version-gated at the
	// call site rather than sent blindly.
	idleSession time.Duration
}

// defaultConnectionTimeouts are the values used when the user configures none.
//
// statement 30s: comfortably above the slowest legitimate catalog query
// measured on the 52-database rig, far below any human-noticeable stall.
// lock 2s: short on purpose. Waiting on a lock is never useful to us — the data
// will still be there next cycle — and every second we wait is a second the
// customer's queries may spend queued behind us.
var defaultConnectionTimeouts = connectionTimeouts{
	statement: 30 * time.Second,
	lock:      2 * time.Second,
}

// connectionOptions renders the timeouts as a libpq "options" parameter.
//
// Values are rendered in milliseconds with an explicit unit. Backslash and
// space are the only characters libpq treats specially inside options, and
// since every value here is a generated integer, no user-controlled text
// reaches this string.
func (t connectionTimeouts) connectionOptions() string {
	var opts []string
	if t.statement > 0 {
		opts = append(opts, fmt.Sprintf("-c statement_timeout=%dms", t.statement.Milliseconds()))
	}
	if t.lock > 0 {
		opts = append(opts, fmt.Sprintf("-c lock_timeout=%dms", t.lock.Milliseconds()))
	}
	if t.idleSession > 0 {
		opts = append(opts, fmt.Sprintf("-c idle_session_timeout=%dms", t.idleSession.Milliseconds()))
	}
	if len(opts) == 0 {
		return ""
	}
	return strings.Join(opts, " ")
}

func sslConnectionString(tls configtls.ClientConfig) string {
	if tls.Insecure {
		return "sslmode='disable'"
	}

	conn := ""

	if tls.InsecureSkipVerify {
		conn += "sslmode='require'"
	} else {
		conn += "sslmode='verify-full'"
	}

	if tls.CAFile != "" {
		conn += fmt.Sprintf(" sslrootcert='%s'", tls.CAFile)
	}

	if tls.KeyFile != "" {
		conn += fmt.Sprintf(" sslkey='%s'", tls.KeyFile)
	}

	if tls.CertFile != "" {
		conn += fmt.Sprintf(" sslcert='%s'", tls.CertFile)
	}

	return conn
}

func (c postgreSQLConfig) ConnectionString() (string, error) {
	// postgres will assume the supplied user as the database name if none is provided,
	// so we must specify a database name even when we are just collecting the list of databases.
	database := defaultPostgreSQLDatabase
	if c.database != "" {
		database = c.database
	}

	host, port, err := net.SplitHostPort(c.address.Endpoint)
	if err != nil {
		return "", err
	}

	if c.address.Transport == confignet.TransportTypeUnix {
		// lib/pg expects a unix socket host to start with a "/" and appends the appropriate .s.PGSQL.port internally
		host = "/" + host
	}

	dsn := fmt.Sprintf("port=%s host=%s user=%s password=%s dbname=%s %s",
		port, host, c.username, c.password, database, sslConnectionString(c.tls))

	// application_name identifies our backends in pg_stat_activity. It is what
	// lets a DBA see which connections are ours, lets us count our own
	// connections against the role's limit, and lets the customer target us in
	// a pg_terminate_backend if we ever misbehave.
	dsn += fmt.Sprintf(" application_name=%s", monitoringApplicationName)

	if opts := c.timeouts.connectionOptions(); opts != "" {
		// Single-quoted because the value contains spaces.
		dsn += fmt.Sprintf(" options='%s'", opts)
	}

	return dsn, nil
}

func (c *postgreSQLClient) Close() error {
	if c.closeFn != nil {
		return c.closeFn()
	}
	return nil
}

type connectionStat struct {
	database string
	user     string
	app      string
	state    string
	count    int64
}

type databaseStats struct {
	transactionCommitted int64
	transactionRollback  int64
	deadlocks            int64
	tempIo               int64
	tempFiles            int64
	tupUpdated           int64
	tupReturned          int64
	tupFetched           int64
	tupInserted          int64
	tupDeleted           int64
	blksHit              int64
	blksRead             int64
	blkReadTime          float64
	blkWriteTime         float64
}

func (c *postgreSQLClient) getDatabaseStats(ctx context.Context, sel databaseSelection) (map[databaseName]databaseStats, error) {
	query, args := sel.appendDatnameFilter(
		"SELECT datname, xact_commit, xact_rollback, deadlocks, temp_files, temp_bytes, tup_updated, tup_returned, tup_fetched, tup_inserted, tup_deleted, blks_hit, blks_read, blk_read_time, blk_write_time FROM pg_stat_database",
		"datname", false)

	rows, err := c.client.QueryContext(ctx, query+";", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var errs error
	dbStats := map[databaseName]databaseStats{}

	for rows.Next() {
		// pg_stat_database carries one row with a NULL datname holding the
		// statistics for shared objects, which belong to no database. Scanning
		// it into a plain string fails, so the column is read as nullable and
		// the row is skipped below; previously this row was filtered out
		// incidentally by the WHERE clause the old helper always added.
		var datname sql.NullString
		var transactionCommitted, transactionRollback, deadlocks, tempIo, tempFiles, tupUpdated, tupReturned, tupFetched, tupInserted, tupDeleted, blksHit, blksRead int64
		var blkReadTime, blkWriteTime float64
		err = rows.Scan(&datname, &transactionCommitted, &transactionRollback, &deadlocks, &tempFiles, &tempIo, &tupUpdated, &tupReturned, &tupFetched, &tupInserted, &tupDeleted, &blksHit, &blksRead, &blkReadTime, &blkWriteTime)
		if err != nil {
			errs = multierr.Append(errs, err)
			continue
		}
		if datname.Valid && datname.String != "" {
			dbStats[databaseName(datname.String)] = databaseStats{
				transactionCommitted: transactionCommitted,
				transactionRollback:  transactionRollback,
				deadlocks:            deadlocks,
				tempIo:               tempIo,
				tempFiles:            tempFiles,
				tupUpdated:           tupUpdated,
				tupReturned:          tupReturned,
				tupFetched:           tupFetched,
				tupInserted:          tupInserted,
				tupDeleted:           tupDeleted,
				blksHit:              blksHit,
				blksRead:             blksRead,
				blkReadTime:          blkReadTime,  // requires track_io_timing = on
				blkWriteTime:         blkWriteTime, // requires track_io_timing = on
			}
		}
	}
	return dbStats, errs
}

type databaseLocks struct {
	relation string
	mode     string
	lockType string
	locks    int64
}

func (c *postgreSQLClient) getDatabaseLocks(ctx context.Context) ([]databaseLocks, error) {
	query := `SELECT relname AS relation, mode, locktype,COUNT(pid)
	AS locks FROM pg_locks
	JOIN pg_class ON pg_locks.relation = pg_class.oid
	GROUP BY relname, mode, locktype;`

	rows, err := c.client.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("unable to query pg_locks and pg_locks.relation: %w", err)
	}
	defer rows.Close()
	var dl []databaseLocks
	var errs []error
	for rows.Next() {
		var relation, mode, lockType string
		var locks int64
		err = rows.Scan(&relation, &mode, &lockType, &locks)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		dl = append(dl, databaseLocks{
			relation: relation,
			mode:     mode,
			lockType: lockType,
			locks:    locks,
		})
	}
	return dl, multierr.Combine(errs...)
}

// getBackends returns a map of database names to the number of active connections
func (c *postgreSQLClient) getBackends(ctx context.Context, sel databaseSelection) (map[databaseName]int64, error) {
	query, args := sel.appendDatnameFilter(
		"SELECT datname, count(*) as count from pg_stat_activity", "datname", false)
	rows, err := c.client.QueryContext(ctx, query+" GROUP BY datname;", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ars := map[databaseName]int64{}
	var errors error
	for rows.Next() {
		// pg_stat_activity rows for background workers (autovacuum launcher,
		// walwriter, checkpointer) have a NULL datname: they belong to no
		// database. They are skipped rather than failing the scan.
		var datname sql.NullString
		var count int64
		err = rows.Scan(&datname, &count)
		if err != nil {
			errors = multierr.Append(errors, err)
			continue
		}
		if datname.Valid && datname.String != "" {
			ars[databaseName(datname.String)] = count
		}
	}
	return ars, errors
}

func (c *postgreSQLClient) getConnectionStats(ctx context.Context, sel databaseSelection) (map[databaseName][]connectionStat, error) {
	query, args := sel.appendDatnameFilter(
		"SELECT datname, usename, application_name, state, count(*) FROM pg_stat_activity",
		"datname", false)
	query += " GROUP BY 1, 2, 3, 4;"

	rows, err := c.client.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	stats := map[databaseName][]connectionStat{}
	var errs error
	for rows.Next() {
		var (
			datname, user, app, state sql.NullString
			count                     int64
		)
		err = rows.Scan(&datname, &user, &app, &state, &count)
		if err != nil {
			errs = multierr.Append(errs, err)
			continue
		}
		if datname.String != "" {
			stats[databaseName(datname.String)] = append(stats[databaseName(datname.String)], connectionStat{
				database: datname.String,
				user:     user.String,
				app:      app.String,
				state:    state.String,
				count:    count,
			})
		}
	}
	return stats, multierr.Combine(errs)
}

func (c *postgreSQLClient) getDatabaseSize(ctx context.Context, sel databaseSelection) (map[databaseName]int64, error) {
	query, args := sel.appendDatnameFilter(
		"SELECT datname, pg_database_size(datname) FROM pg_catalog.pg_database WHERE datistemplate = false",
		"datname", true)
	rows, err := c.client.QueryContext(ctx, query+";", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sizes := map[databaseName]int64{}
	var errors error
	for rows.Next() {
		var datname string
		var size int64
		err = rows.Scan(&datname, &size)
		if err != nil {
			errors = multierr.Append(errors, err)
			continue
		}
		if datname != "" {
			sizes[databaseName(datname)] = size
		}
	}
	return sizes, errors
}

// tableStats contains a result for a row of the getDatabaseTableMetrics result
type tableStats struct {
	database         string
	schema           string
	table            string
	live             int64
	dead             int64
	inserts          int64
	upd              int64
	del              int64
	hotUpd           int64
	seqScans         int64
	size             int64
	vacuumCount      int64
	autovacuumCount  int64
	analyzeCount     int64
	autoanalyzeCount int64
	toastSize        int64
}

func (c *postgreSQLClient) getDatabaseTableMetrics(ctx context.Context, db string) (map[tableIdentifier]tableStats, error) {
	query :=
		`SELECT
			s.schemaname AS schema,
			s.relname AS table,
			s.n_live_tup AS live,
			s.n_dead_tup AS dead,
			s.n_tup_ins AS ins,
			s.n_tup_upd AS upd,
			s.n_tup_del AS del,
			s.n_tup_hot_upd AS hot_upd,
			s.seq_scan AS seq_scans,
			pg_relation_size(s.relid) AS table_size,
			s.vacuum_count,
			s.autovacuum_count,
			s.analyze_count,
			s.autoanalyze_count,
			COALESCE(pg_relation_size(c.reltoastrelid), 0) AS toast_size
		FROM pg_stat_user_tables s
		JOIN pg_class c ON c.oid = s.relid;`

	ts := map[tableIdentifier]tableStats{}
	var errors error
	rows, err := c.client.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var schema, table string
		var live, dead, ins, upd, del, hotUpd, seqScans, tableSize, vacuumCount, autovacuumCount, analyzeCount, autoanalyzeCount, toastSize int64
		err = rows.Scan(&schema, &table, &live, &dead, &ins, &upd, &del, &hotUpd, &seqScans, &tableSize, &vacuumCount, &autovacuumCount, &analyzeCount, &autoanalyzeCount, &toastSize)
		if err != nil {
			errors = multierr.Append(errors, err)
			continue
		}
		ts[tableKey(db, schema, table)] = tableStats{
			database:         db,
			schema:           schema,
			table:            table,
			live:             live,
			dead:             dead,
			inserts:          ins,
			upd:              upd,
			del:              del,
			hotUpd:           hotUpd,
			seqScans:         seqScans,
			size:             tableSize,
			vacuumCount:      vacuumCount,
			autovacuumCount:  autovacuumCount,
			analyzeCount:     analyzeCount,
			autoanalyzeCount: autoanalyzeCount,
			toastSize:        toastSize,
		}
	}
	return ts, errors
}

type tableIOStats struct {
	database  string
	schema    string
	table     string
	heapRead  int64
	heapHit   int64
	idxRead   int64
	idxHit    int64
	toastRead int64
	toastHit  int64
	tidxRead  int64
	tidxHit   int64
}

func (c *postgreSQLClient) getBlocksReadByTable(ctx context.Context, db string) (map[tableIdentifier]tableIOStats, error) {
	query := `SELECT schemaname as schema, relname AS table,
	coalesce(heap_blks_read, 0) AS heap_read,
	coalesce(heap_blks_hit, 0) AS heap_hit,
	coalesce(idx_blks_read, 0) AS idx_read,
	coalesce(idx_blks_hit, 0) AS idx_hit,
	coalesce(toast_blks_read, 0) AS toast_read,
	coalesce(toast_blks_hit, 0) AS toast_hit,
	coalesce(tidx_blks_read, 0) AS tidx_read,
	coalesce(tidx_blks_hit, 0) AS tidx_hit
	FROM pg_statio_user_tables;`

	tios := map[tableIdentifier]tableIOStats{}
	var errors error
	rows, err := c.client.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var schema, table string
		var heapRead, heapHit, idxRead, idxHit, toastRead, toastHit, tidxRead, tidxHit int64
		err = rows.Scan(&schema, &table, &heapRead, &heapHit, &idxRead, &idxHit, &toastRead, &toastHit, &tidxRead, &tidxHit)
		if err != nil {
			errors = multierr.Append(errors, err)
			continue
		}
		tios[tableKey(db, schema, table)] = tableIOStats{
			database:  db,
			schema:    schema,
			table:     table,
			heapRead:  heapRead,
			heapHit:   heapHit,
			idxRead:   idxRead,
			idxHit:    idxHit,
			toastRead: toastRead,
			toastHit:  toastHit,
			tidxRead:  tidxRead,
			tidxHit:   tidxHit,
		}
	}
	return tios, errors
}

// tableBloatStats contains bloat estimation for a table
type tableBloatStats struct {
	database string
	schema   string
	table    string
	bloat    float64
}

// indexBloatStats contains bloat estimation for an index
type indexBloatStats struct {
	database  string
	schema    string
	table     string
	indexName string
	bloat     float64
}

// getTableBloatStats estimates table bloat using pg_stats and pg_class
// Adapted from https://wiki.postgresql.org/wiki/Show_database_bloat
func (c *postgreSQLClient) getTableBloatStats(ctx context.Context, db string) (map[tableIdentifier]tableBloatStats, error) {
	query := `SELECT
		schemaname, relname,
		ROUND((CASE WHEN otta=0 THEN 0.0 ELSE sml.relpages::float/otta END)::numeric,1) AS tbloat
	FROM (
		SELECT
		schemaname, tablename, cc.relname as relname, cc.relpages,
		CEIL((cc.reltuples*((datahdr+ma-
			(CASE WHEN datahdr%ma=0 THEN ma ELSE datahdr%ma END))+nullhdr2+4))/(bs-20::float)) AS otta
		FROM (
		SELECT
			ma,bs,schemaname,tablename,
			(datawidth+(hdr+ma-(case when hdr%ma=0 THEN ma ELSE hdr%ma END)))::numeric AS datahdr,
			(maxfracsum*(nullhdr+ma-(case when nullhdr%ma=0 THEN ma ELSE nullhdr%ma END))) AS nullhdr2
		FROM (
			SELECT
		schemaname, tablename, hdr, ma, bs,
		SUM((1-null_frac)*avg_width) AS datawidth,
		MAX(null_frac) AS maxfracsum,
		hdr+(
			SELECT 1+count(*)/8
			FROM pg_stats s2
			WHERE null_frac<>0 AND s2.schemaname = s.schemaname AND s2.tablename = s.tablename
		) AS nullhdr
			FROM pg_stats s, (
		SELECT
			(SELECT current_setting('block_size')::numeric) AS bs,
			CASE WHEN substring(v,12,3) IN ('8.0','8.1','8.2') THEN 27 ELSE 23 END AS hdr,
			CASE WHEN v ~ 'mingw32' THEN 8 ELSE 4 END AS ma
		FROM (SELECT version() AS v) AS foo
			) AS constants
			GROUP BY 1,2,3,4,5
		) AS foo
		) AS rs
		JOIN pg_class cc ON cc.relname = rs.tablename
		JOIN pg_namespace nn ON cc.relnamespace = nn.oid
		AND nn.nspname = rs.schemaname
		AND nn.nspname NOT IN ('pg_catalog', 'information_schema')
	) AS sml;`

	stats := map[tableIdentifier]tableBloatStats{}
	rows, err := c.client.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var errs error
	for rows.Next() {
		var schema, table string
		var bloat float64
		err = rows.Scan(&schema, &table, &bloat)
		if err != nil {
			errs = multierr.Append(errs, err)
			continue
		}
		stats[tableKey(db, schema, table)] = tableBloatStats{
			database: db,
			schema:   schema,
			table:    table,
			bloat:    bloat,
		}
	}
	return stats, errs
}

// getIndexBloatStats estimates index bloat using pg_stats and pg_class
// Adapted from https://wiki.postgresql.org/wiki/Show_database_bloat
func (c *postgreSQLClient) getIndexBloatStats(ctx context.Context, db string) (map[indexIdentifer]indexBloatStats, error) {
	query := `SELECT
		schemaname, relname, iname,
		ROUND((CASE WHEN iotta=0 OR ipages=0 THEN 0.0 ELSE ipages::float/iotta END)::numeric,1) AS ibloat
	FROM (
		SELECT
		schemaname, cc.relname as relname,
		COALESCE(c2.relname,'?') AS iname, COALESCE(c2.relpages,0) AS ipages,
		COALESCE(CEIL((c2.reltuples*(datahdr-12))/(bs-20::float)),0) AS iotta
		FROM (
		SELECT
			ma,bs,schemaname,tablename,
			(datawidth+(hdr+ma-(case when hdr%ma=0 THEN ma ELSE hdr%ma END)))::numeric AS datahdr,
			(maxfracsum*(nullhdr+ma-(case when nullhdr%ma=0 THEN ma ELSE nullhdr%ma END))) AS nullhdr2
		FROM (
			SELECT
		schemaname, tablename, hdr, ma, bs,
		SUM((1-null_frac)*avg_width) AS datawidth,
		MAX(null_frac) AS maxfracsum,
		hdr+(
			SELECT 1+count(*)/8
			FROM pg_stats s2
			WHERE null_frac<>0 AND s2.schemaname = s.schemaname AND s2.tablename = s.tablename
		) AS nullhdr
			FROM pg_stats s, (
		SELECT
			(SELECT current_setting('block_size')::numeric) AS bs,
			CASE WHEN substring(v,12,3) IN ('8.0','8.1','8.2') THEN 27 ELSE 23 END AS hdr,
			CASE WHEN v ~ 'mingw32' THEN 8 ELSE 4 END AS ma
		FROM (SELECT version() AS v) AS foo
			) AS constants
			GROUP BY 1,2,3,4,5
		) AS foo
		) AS rs
		JOIN pg_class cc ON cc.relname = rs.tablename
		JOIN pg_namespace nn ON cc.relnamespace = nn.oid
		AND nn.nspname = rs.schemaname
		AND nn.nspname NOT IN ('pg_catalog', 'information_schema')
		LEFT JOIN pg_index i ON indrelid = cc.oid
		LEFT JOIN pg_class c2 ON c2.oid = i.indexrelid
	) AS sml WHERE iname <> '?';`

	stats := map[indexIdentifer]indexBloatStats{}
	rows, err := c.client.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var errs error
	for rows.Next() {
		var schema, table, indexName string
		var bloat float64
		err = rows.Scan(&schema, &table, &indexName, &bloat)
		if err != nil {
			errs = multierr.Append(errs, err)
			continue
		}
		stats[indexKey(db, schema, table, indexName)] = indexBloatStats{
			database:  db,
			schema:    schema,
			table:     table,
			indexName: indexName,
			bloat:     bloat,
		}
	}
	return stats, errs
}

type indexStat struct {
	index      string
	table      string
	schema     string
	database   string
	size       int64
	scans      int64
	tuplesRead int64
	blocksRead int64
	blocksHit  int64
}

func (c *postgreSQLClient) getIndexStats(ctx context.Context, database string) (map[indexIdentifer]indexStat, error) {
	query := `SELECT i.schemaname, i.relname, i.indexrelname,
	pg_relation_size(i.indexrelid) AS index_size,
	i.idx_scan,
	i.idx_tup_read,
	io.idx_blks_read,
	io.idx_blks_hit
	FROM pg_stat_user_indexes i
	JOIN pg_statio_user_indexes io ON i.indexrelid = io.indexrelid;`

	stats := map[indexIdentifer]indexStat{}

	rows, err := c.client.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var errs []error
	for rows.Next() {
		var (
			schema, table, index                                     string
			indexSize, indexScans, tuplesRead, blocksRead, blocksHit int64
		)
		err := rows.Scan(&schema, &table, &index, &indexSize, &indexScans, &tuplesRead, &blocksRead, &blocksHit)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		stats[indexKey(database, schema, table, index)] = indexStat{
			index:      index,
			table:      table,
			schema:     schema,
			database:   database,
			size:       indexSize,
			scans:      indexScans,
			tuplesRead: tuplesRead,
			blocksRead: blocksRead,
			blocksHit:  blocksHit,
		}
	}
	return stats, multierr.Combine(errs...)
}

func (c *postgreSQLClient) getWALStats(ctx context.Context) (int64, int64, error) {
	query := `SELECT count(*), coalesce(sum(size), 0) FROM pg_ls_waldir();`
	row := c.client.QueryRowContext(ctx, query)
	var count, size int64
	if err := row.Scan(&count, &size); err != nil {
		return 0, 0, err
	}
	return count, size, nil
}

// getTransactionsStats measures every open transaction. One that is idle in between its statements
// holds its locks and stops vacuum like a running one.
func (c *postgreSQLClient) getTransactionsStats(ctx context.Context) (float64, float64, error) {
	query := `SELECT
		coalesce(max(EXTRACT(EPOCH FROM (now() - xact_start))), 0) * 1000,
		coalesce(sum(EXTRACT(EPOCH FROM (now() - xact_start))), 0) * 1000
		FROM pg_stat_activity
		WHERE state <> 'idle';`
	row := c.client.QueryRowContext(ctx, query)
	var maxDuration, sumDuration float64
	if err := row.Scan(&maxDuration, &sumDuration); err != nil {
		return 0, 0, err
	}
	return maxDuration, sumDuration, nil
}

type functionStat struct {
	function string
	schema   string
	database string
	calls    int64
}

func (c *postgreSQLClient) getFunctionStats(ctx context.Context, database string) (map[functionIdentifer]functionStat, error) {
	query := `WITH overloaded_funcs AS (
 SELECT funcname
   FROM pg_stat_user_functions s
  GROUP BY s.funcname
 HAVING COUNT(*) > 1
)
SELECT s.schemaname,
       CASE WHEN o.funcname IS NULL OR p.proargnames IS NULL THEN p.proname
            ELSE p.proname || '_' || array_to_string(p.proargnames, '_')
        END funcname,
        s.calls
  FROM pg_proc p
  JOIN pg_stat_user_functions s
    ON p.oid = s.funcid
  LEFT JOIN overloaded_funcs o
    ON o.funcname = s.funcname;`

	stats := map[functionIdentifer]functionStat{}

	rows, err := c.client.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var errs []error
	for rows.Next() {
		var (
			schema, function string
			calls            int64
		)
		err := rows.Scan(&schema, &function, &calls)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		stats[functionKey(database, schema, function)] = functionStat{
			function: function,
			schema:   schema,
			database: database,
			calls:    calls,
		}
	}
	return stats, multierr.Combine(errs...)
}

type bgStat struct {
	checkpointsReq       int64
	checkpointsScheduled int64
	checkpointWriteTime  float64
	checkpointSyncTime   float64
	bgWrites             int64
	bufferBackendWrites  int64
	bufferFsyncWrites    int64
	bufferCheckpoints    int64
	buffersAllocated     int64
	maxWritten           int64
}

func (c *postgreSQLClient) getBGWriterStats(ctx context.Context) (*bgStat, error) {
	version, err := c.getVersion(ctx)
	if err != nil {
		return nil, err
	}

	major, err := parseMajorVersion(version)
	if err != nil {
		return nil, err
	}

	var (
		checkpointsReq, checkpointsScheduled               int64
		checkpointSyncTime, checkpointWriteTime            float64
		bgWrites, bufferCheckpoints, bufferAllocated       int64
		bufferBackendWrites, bufferFsyncWrites, maxWritten int64
	)

	if major < 17 {
		query := `SELECT
		checkpoints_req AS checkpoint_req,
		checkpoints_timed AS checkpoint_scheduled,
		checkpoint_write_time AS checkpoint_duration_write,
		checkpoint_sync_time AS checkpoint_duration_sync,
		buffers_clean AS bg_writes,
		buffers_backend AS backend_writes,
		buffers_backend_fsync AS buffers_written_fsync,
		buffers_checkpoint AS buffers_checkpoints,
		buffers_alloc AS buffers_allocated,
		maxwritten_clean AS maxwritten_count
		FROM pg_stat_bgwriter;`

		row := c.client.QueryRowContext(ctx, query)

		if err := row.Scan(
			&checkpointsReq,
			&checkpointsScheduled,
			&checkpointWriteTime,
			&checkpointSyncTime,
			&bgWrites,
			&bufferBackendWrites,
			&bufferFsyncWrites,
			&bufferCheckpoints,
			&bufferAllocated,
			&maxWritten,
		); err != nil {
			return nil, err
		}
		return &bgStat{
			checkpointsReq:       checkpointsReq,
			checkpointsScheduled: checkpointsScheduled,
			checkpointWriteTime:  checkpointWriteTime,
			checkpointSyncTime:   checkpointSyncTime,
			bgWrites:             bgWrites,
			bufferBackendWrites:  bufferBackendWrites,
			bufferFsyncWrites:    bufferFsyncWrites,
			bufferCheckpoints:    bufferCheckpoints,
			buffersAllocated:     bufferAllocated,
			maxWritten:           maxWritten,
		}, nil
	}
	query := `SELECT
		cp.num_requested AS checkpoint_req,
		cp.num_timed AS checkpoint_scheduled,
		cp.write_time AS checkpoint_duration_write,
		cp.sync_time AS checkpoint_duration_sync,
		cp.buffers_written AS buffers_checkpoints,
		bg.buffers_clean AS bg_writes,
		bg.buffers_alloc AS buffers_allocated,
		bg.maxwritten_clean AS maxwritten_count
		FROM pg_stat_bgwriter bg, pg_stat_checkpointer cp;`

	row := c.client.QueryRowContext(ctx, query)

	if err := row.Scan(
		&checkpointsReq,
		&checkpointsScheduled,
		&checkpointWriteTime,
		&checkpointSyncTime,
		&bufferCheckpoints,
		&bgWrites,
		&bufferAllocated,
		&maxWritten,
	); err != nil {
		return nil, err
	}

	return &bgStat{
		checkpointsReq:       checkpointsReq,
		checkpointsScheduled: checkpointsScheduled,
		checkpointWriteTime:  checkpointWriteTime,
		checkpointSyncTime:   checkpointSyncTime,
		bgWrites:             bgWrites,
		bufferBackendWrites:  -1, // Not found in pg17+ tables
		bufferFsyncWrites:    -1, // Not found in pg17+ tables
		bufferCheckpoints:    bufferCheckpoints,
		buffersAllocated:     bufferAllocated,
		maxWritten:           maxWritten,
	}, nil
}

func (c *postgreSQLClient) getMaxConnections(ctx context.Context) (int64, error) {
	query := `SHOW max_connections;`
	row := c.client.QueryRowContext(ctx, query)
	var maxConns int64
	err := row.Scan(&maxConns)
	return maxConns, err
}

// replicaState is what a server in recovery knows about its own replication.
type replicaState struct {
	// source is "host:port" of the sender, empty when it cannot be told.
	source    string
	streaming bool
	// hasStreaming is false when the role cannot see the WAL receiver's status: without
	// pg_read_all_stats, pg_stat_wal_receiver shows only the pid and nulls every other column.
	hasStreaming  bool
	lagSeconds    float64
	hasLag        bool
	plannedDelayS float64
}

// getReplicaState returns nil on a server that is not in recovery. One query:
// the WAL receiver row is left-joined, so a standby that lost its primary (no
// row) still reports its state.
func (c *postgreSQLClient) getReplicaState(ctx context.Context) (*replicaState, error) {
	// pg_last_xact_replay_timestamp() is null until the first replayed commit;
	// then the lag is only known when everything received is replayed.
	// Reading pg_stat_wal_receiver sender_host/port and the primary_conninfo setting needs pg_monitor.
	query := `SELECT
		pg_is_in_recovery(),
		w.pid IS NOT NULL,
		w.status,
		coalesce(w.sender_host, ''),
		coalesce(w.sender_port, 0),
		coalesce(pg_last_wal_receive_lsn() = pg_last_wal_replay_lsn(), false),
		EXTRACT(EPOCH FROM (now() - pg_last_xact_replay_timestamp()))::float8,
		coalesce((SELECT setting::float8 / 1000 FROM pg_settings WHERE name = 'recovery_min_apply_delay'), 0),
		coalesce((SELECT setting FROM pg_settings WHERE name = 'primary_conninfo'), '')
	FROM (SELECT 1) AS one LEFT JOIN pg_stat_wal_receiver w ON true`
	var (
		inRecovery, hasReceiver, caughtUp bool
		status                            sql.NullString
		senderHost, conninfo              string
		senderPort                        int64
		sinceReplay                       sql.NullFloat64
		plannedDelay                      float64
	)
	err := c.client.QueryRowContext(ctx, query).Scan(&inRecovery, &hasReceiver, &status, &senderHost, &senderPort, &caughtUp, &sinceReplay, &plannedDelay, &conninfo)
	if err != nil {
		return nil, fmt.Errorf("unable to query replica state: %w", err)
	}
	if !inRecovery {
		return nil, nil
	}
	state := &replicaState{
		streaming:     status.String == "streaming",
		hasStreaming:  !hasReceiver || status.Valid,
		plannedDelayS: plannedDelay,
	}
	switch {
	case senderHost != "":
		state.source = net.JoinHostPort(senderHost, strconv.FormatInt(senderPort, 10))
	default:
		state.source = primaryConninfoSource(conninfo)
	}
	switch {
	case hasReceiver && caughtUp:
		state.lagSeconds, state.hasLag = 0, true
	case sinceReplay.Valid:
		state.lagSeconds, state.hasLag = math.Max(sinceReplay.Float64, 0), true
	}
	return state, nil
}

// primaryConninfoSource returns "host:port" from a primary_conninfo value and
// nothing else: the string can hold a password, so no other part leaves here.
func primaryConninfoSource(conninfo string) string {
	if strings.HasPrefix(conninfo, "postgres://") || strings.HasPrefix(conninfo, "postgresql://") {
		converted, err := pq.ParseURL(conninfo)
		if err != nil {
			return ""
		}
		conninfo = converted
	}
	host, port := "", "5432"
	for _, pair := range splitConninfo(conninfo) {
		switch pair[0] {
		case "host", "hostaddr":
			if host == "" || pair[0] == "host" {
				host = strings.Split(pair[1], ",")[0]
			}
		case "port":
			port = strings.Split(pair[1], ",")[0]
		}
	}
	if host == "" {
		return ""
	}
	return net.JoinHostPort(host, port)
}

// splitConninfo reads "key=value key='quoted value'" pairs.
func splitConninfo(conninfo string) [][2]string {
	var pairs [][2]string
	rest := strings.TrimSpace(conninfo)
	for rest != "" {
		eq := strings.IndexByte(rest, '=')
		if eq < 0 {
			break
		}
		key := strings.TrimSpace(rest[:eq])
		rest = strings.TrimLeft(rest[eq+1:], " ")
		var value strings.Builder
		if strings.HasPrefix(rest, "'") {
			rest = rest[1:]
			for len(rest) > 0 && rest[0] != '\'' {
				if rest[0] == '\\' && len(rest) > 1 {
					rest = rest[1:]
				}
				value.WriteByte(rest[0])
				rest = rest[1:]
			}
			if len(rest) > 0 {
				rest = rest[1:]
			}
		} else {
			end := strings.IndexAny(rest, " \t")
			if end < 0 {
				end = len(rest)
			}
			value.WriteString(rest[:end])
			rest = rest[end:]
		}
		pairs = append(pairs, [2]string{key, value.String()})
		rest = strings.TrimLeft(rest, " \t")
	}
	return pairs
}

type replicationSlot struct {
	name          string
	slotType      string
	active        bool
	retainedBytes int64
}

// getReplicationSlots reports the WAL each slot keeps. A slot nobody uses
// keeps WAL forever and fills the disk, so inactive slots are the point.
func (c *postgreSQLClient) getReplicationSlots(ctx context.Context) ([]replicationSlot, error) {
	query := `SELECT slot_name, slot_type, active,
		coalesce(pg_wal_lsn_diff(
			CASE WHEN pg_is_in_recovery() THEN pg_last_wal_receive_lsn() ELSE pg_current_wal_lsn() END,
			restart_lsn), 0)::bigint
	FROM pg_replication_slots WHERE restart_lsn IS NOT NULL;`
	rows, err := c.client.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("unable to query pg_replication_slots: %w", err)
	}
	defer rows.Close()
	var slots []replicationSlot
	for rows.Next() {
		var slot replicationSlot
		if err = rows.Scan(&slot.name, &slot.slotType, &slot.active, &slot.retainedBytes); err != nil {
			return nil, fmt.Errorf("unable to scan pg_replication_slots: %w", err)
		}
		slots = append(slots, slot)
	}
	return slots, rows.Err()
}

// getTransactionIDAges reads every database, templates included: a template
// that is never vacuumed holds the whole server at its age.
func (c *postgreSQLClient) getTransactionIDAges(ctx context.Context) (map[databaseName]int64, error) {
	rows, err := c.client.QueryContext(ctx, `SELECT datname, age(datfrozenxid)::bigint FROM pg_database;`)
	if err != nil {
		return nil, fmt.Errorf("unable to query transaction ID age: %w", err)
	}
	defer rows.Close()
	ages := map[databaseName]int64{}
	for rows.Next() {
		var name string
		var age int64
		if err = rows.Scan(&name, &age); err != nil {
			return nil, fmt.Errorf("unable to scan transaction ID age: %w", err)
		}
		ages[databaseName(name)] = age
	}
	return ages, rows.Err()
}

func (c *postgreSQLClient) getActiveConnections(ctx context.Context) (int64, error) {
	query := `SELECT COUNT(*) FROM pg_stat_activity WHERE state = 'active';`
	row := c.client.QueryRowContext(ctx, query)
	var activeConns int64
	err := row.Scan(&activeConns)
	return activeConns, err
}

type replicationStats struct {
	clientAddr   string
	pendingBytes int64
	flushLagInt  int64 // Deprecated
	replayLagInt int64 // Deprecated
	writeLagInt  int64 // Deprecated
	flushLag     float64
	replayLag    float64
	writeLag     float64
}

func (c *postgreSQLClient) getDeprecatedReplicationStats(ctx context.Context) ([]replicationStats, error) {
	query := `SELECT
	coalesce(cast(client_addr as varchar), 'unix') AS client_addr,
	coalesce(pg_wal_lsn_diff(pg_current_wal_lsn(), replay_lsn), -1) AS replication_bytes_pending,
	extract('epoch' from coalesce(write_lag, '-1 seconds'))::integer,
	extract('epoch' from coalesce(flush_lag, '-1 seconds'))::integer,
	extract('epoch' from coalesce(replay_lag, '-1 seconds'))::integer
	FROM pg_stat_replication;
	`
	rows, err := c.client.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("unable to query pg_stat_replication: %w", err)
	}
	defer rows.Close()
	var rs []replicationStats
	var errors error
	for rows.Next() {
		var client string
		var replicationBytes int64
		var writeLagInt, flushLagInt, replayLagInt int64
		err = rows.Scan(&client, &replicationBytes,
			&writeLagInt, &flushLagInt, &replayLagInt)
		if err != nil {
			errors = multierr.Append(errors, err)
			continue
		}
		rs = append(rs, replicationStats{
			clientAddr:   client,
			pendingBytes: replicationBytes,
			replayLagInt: replayLagInt,
			writeLagInt:  writeLagInt,
			flushLagInt:  flushLagInt,
		})
	}

	return rs, errors
}

func (c *postgreSQLClient) getReplicationStats(ctx context.Context) ([]replicationStats, error) {
	if !preciseLagMetricsFg.IsEnabled() {
		return c.getDeprecatedReplicationStats(ctx)
	}

	query := `SELECT
	coalesce(cast(client_addr as varchar), 'unix') AS client_addr,
	coalesce(pg_wal_lsn_diff(pg_current_wal_lsn(), replay_lsn), -1) AS replication_bytes_pending,
	extract('epoch' from coalesce(write_lag, '-1 seconds'))::decimal AS write_lag_fractional,
	extract('epoch' from coalesce(flush_lag, '-1 seconds'))::decimal AS flush_lag_fractional,
	extract('epoch' from coalesce(replay_lag, '-1 seconds'))::decimal AS replay_lag_fractional
	FROM pg_stat_replication;
	`
	rows, err := c.client.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("unable to query pg_stat_replication: %w", err)
	}
	defer rows.Close()
	var rs []replicationStats
	var errors error
	for rows.Next() {
		var client string
		var replicationBytes int64
		var writeLag, flushLag, replayLag float64
		err = rows.Scan(&client, &replicationBytes, &writeLag, &flushLag, &replayLag)
		if err != nil {
			errors = multierr.Append(errors, err)
			continue
		}
		rs = append(rs, replicationStats{
			clientAddr:   client,
			pendingBytes: replicationBytes,
			replayLag:    replayLag,
			writeLag:     writeLag,
			flushLag:     flushLag,
		})
	}

	return rs, errors
}

type RowStats struct {
	relationName   string
	rowsReturned   int64
	rowsFetched    int64
	rowsInserted   int64
	rowsUpdated    int64
	rowsDeleted    int64
	rowsHotUpdated int64
	liveRows       int64
	deadRows       int64
}

func (c *postgreSQLClient) getRowStats(ctx context.Context) ([]RowStats, error) {
	query := `SELECT
    relname,
	pg_stat_get_tuples_returned(relid) AS rows_returned,
	pg_stat_get_tuples_fetched(relid) AS rows_fetched,
    pg_stat_get_tuples_inserted(relid) AS rows_inserted,
    pg_stat_get_tuples_updated(relid) AS rows_updated,
    pg_stat_get_tuples_deleted(relid) AS rows_deleted, 
    pg_stat_get_tuples_hot_updated(relid) AS rows_hot_updated,
    pg_stat_get_live_tuples(relid) AS live_rows,
    pg_stat_get_dead_tuples(relid) AS dead_rows
	FROM
    pg_stat_all_tables;
	`

	rows, err := c.client.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("unable to query pg_stat_all_tables:: %w", err)
	}

	defer rows.Close()

	var rs []RowStats
	var errors error

	for rows.Next() {
		var (
			relname        sql.NullString
			rowsReturned   sql.NullInt64
			rowsFetched    sql.NullInt64
			rowsInserted   sql.NullInt64
			rowsUpdated    sql.NullInt64
			rowsDeleted    sql.NullInt64
			rowsHotUpdated sql.NullInt64
			liveRows       sql.NullInt64
			deadRows       sql.NullInt64
		)

		err := rows.Scan(
			&relname,
			&rowsReturned,
			&rowsFetched,
			&rowsInserted,
			&rowsUpdated,
			&rowsDeleted,
			&rowsHotUpdated,
			&liveRows,
			&deadRows,
		)
		if err != nil {
			errors = multierr.Append(errors, err)
		}

		rs = append(rs, RowStats{
			relname.String,
			rowsReturned.Int64,
			rowsFetched.Int64,
			rowsInserted.Int64,
			rowsUpdated.Int64,
			rowsDeleted.Int64,
			rowsHotUpdated.Int64,
			liveRows.Int64,
			deadRows.Int64,
		})
	}
	return rs, errors
}

type queryStats struct {
	key           queryStatsKey
	queryID       string
	queryText     string
	queryCount    int64
	queryExecTime int64
}

// queryStatsKey is PostgreSQL's statement identity. Query IDs alone are not
// unique: the same normalized statement can have separate rows for different
// databases, roles, and top-level status.
type queryStatsKey struct {
	queryID     int64
	database    int64
	user        int64
	topLevel    bool
	hasTopLevel bool
}

// excludedQueryText is not a valid PostgreSQL text value. Caching it prevents
// the receiver from resolving its own ignored statements on every scrape.
const excludedQueryText = "\x00"

func newQueryTextCache(size int) *lru.Cache[queryStatsKey, string] {
	cache, _ := lru.New[queryStatsKey, string](size)
	return cache
}

func (c *postgreSQLClient) getQueryStats(ctx context.Context, sel databaseSelection) ([]queryStats, error) {
	// Gate on the extension's own version, not the server's. pg_upgrade leaves
	// the extension at whatever version the old cluster had, so a PG14+ server
	// can still be on pg_stat_statements 1.8 with no toplevel column at all;
	// selecting it there fails the whole query-metrics path.
	caps, err := c.statementCapabilities(ctx)
	if err != nil {
		return nil, err
	}

	// total_exec_time replaced total_time in extension 1.8.
	execTimeCol := "total_exec_time"
	if !caps.hasExecTimeColumns() {
		execTimeCol = "total_time AS total_exec_time"
	}

	// toplevel arrived in extension 1.9. Selecting a literal keeps the result
	// shape, and therefore the scan destinations, constant across versions.
	hasTopLevel := caps.hasTopLevel()
	topLevelCol := "false"
	if hasTopLevel {
		topLevelCol = "toplevel"
	}

	// pg_stat_statements is keyed on dbid, not on a database name, so the
	// selection is resolved to OIDs in the server rather than in Go. A
	// subquery against pg_database keeps this a single round trip and avoids a
	// separate name-to-OID cache with its own staleness and failure semantics:
	// a database dropped between the two halves simply matches nothing.
	//
	// Rows whose dbid no longer resolves are dropped under an allowlist -
	// they cannot be shown to belong to a selected database - and kept
	// otherwise, matching databaseSelection.includes.
	dbPredicate, args := sel.dbidPredicate("dbid", 1)
	if dbPredicate != "" {
		dbPredicate = " AND " + dbPredicate
	}

	query := fmt.Sprintf(`
    SELECT
      queryid::TEXT,
      dbid::BIGINT,
      userid::BIGINT,
      %s AS toplevel,
      calls,
      %s
	    FROM %s(false)
	    WHERE queryid IS NOT NULL%s;
	`, topLevelCol, execTimeCol, caps.qualify("pg_stat_statements"), dbPredicate)
	rows, err := c.client.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("unable to query pg_stat_statements: %w", err)
	}
	defer rows.Close()
	var qs []queryStats
	var errors error
	for rows.Next() {
		var queryID string
		var databaseID, userID int64
		var topLevel bool
		var queryCount int64
		var queryExecTime float64
		err = rows.Scan(&queryID, &databaseID, &userID, &topLevel, &queryCount, &queryExecTime)
		if err != nil {
			errors = multierr.Append(errors, err)
		}
		queryExectimeNS := int64(queryExecTime * 1000000)
		qs = append(qs, queryStats{
			key: queryStatsKey{
				queryID:     parseQueryID(queryID),
				database:    databaseID,
				user:        userID,
				topLevel:    topLevel,
				hasTopLevel: hasTopLevel,
			},
			queryID:       queryID,
			queryCount:    queryCount,
			queryExecTime: queryExectimeNS,
		})
	}
	return qs, errors
}

func (c *postgreSQLClient) getQueryStatsMax(ctx context.Context) (int, error) {
	var max int
	if err := c.client.QueryRowContext(ctx, "SHOW pg_stat_statements.max").Scan(&max); err != nil {
		return 0, fmt.Errorf("unable to read pg_stat_statements.max: %w", err)
	}
	return max, nil
}

func parseQueryID(value string) int64 {
	queryID, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0
	}
	return queryID
}

// getStatementDeallocations reads pg_stat_statements_info.dealloc: how many
// times the extension discarded its least-executed entries because more
// distinct statements were observed than pg_stat_statements.max allows.
//
// The view arrived with extension 1.9, so below that supported is false and
// nothing is queried. The name is schema-qualified for the same reason the
// other statement queries are.
func (c *postgreSQLClient) getStatementDeallocations(ctx context.Context) (value int64, supported bool, err error) {
	caps, err := c.statementCapabilities(ctx)
	if err != nil {
		return 0, false, err
	}
	if !caps.hasTopLevel() {
		return 0, false, nil
	}
	query := `SELECT dealloc FROM ` + caps.qualify("pg_stat_statements_info")
	if err := c.client.QueryRowContext(ctx, query).Scan(&value); err != nil {
		return 0, true, fmt.Errorf("unable to read pg_stat_statements_info.dealloc: %w", err)
	}
	return value, true, nil
}

// getQueryTexts resolves representative text only for cache misses from the
// lightweight pg_stat_statements(false) pass. Calling the view (rather than
// the false-valued function) is intentional here: PostgreSQL loads its text
// file only when there are unseen statement identities to resolve.
func (c *postgreSQLClient) getQueryTexts(ctx context.Context, keys []queryStatsKey) (map[queryStatsKey]string, error) {
	if len(keys) == 0 {
		return map[queryStatsKey]string{}, nil
	}

	// Qualify the view for the same reason getQueryStats does: an extension
	// installed outside search_path (Supabase uses "extensions") is only
	// reachable by its schema. Leaving this bare resolved counters but never
	// text on those installs, so every statement arrived unnamed.
	caps, err := c.statementCapabilities(ctx)
	if err != nil {
		return nil, err
	}

	queryIDs := make([]int64, 0, len(keys))
	databaseIDs := make([]int64, 0, len(keys))
	userIDs := make([]int64, 0, len(keys))
	topLevels := make([]bool, 0, len(keys))
	for _, key := range keys {
		queryIDs = append(queryIDs, key.queryID)
		databaseIDs = append(databaseIDs, key.database)
		userIDs = append(userIDs, key.user)
		topLevels = append(topLevels, key.topLevel)
	}

	hasTopLevel := keys[0].hasTopLevel
	query := `
    SELECT
      s.queryid::TEXT,
      s.dbid::BIGINT,
      s.userid::BIGINT,
      %s AS toplevel,
      s.query AS raw_query,
      regexp_replace(
          regexp_replace(s.query, '/\*.*?\*/', '', 'g'),
          '--.*$', '', 'gm'
      ) AS query
    FROM %s AS s
    INNER JOIN unnest(%s)
      AS wanted(queryid, dbid, userid%s)
      ON s.queryid = wanted.queryid
      AND s.dbid = wanted.dbid
	      AND s.userid = wanted.userid%s
    WHERE s.query != '<insufficient privilege>';`
	args := []any{pq.Array(queryIDs), pq.Array(databaseIDs), pq.Array(userIDs)}
	selectTopLevel := "false"
	unnestArgs := "$1::BIGINT[], $2::OID[], $3::OID[]"
	unnestColumns := ""
	joinTopLevel := ""
	if hasTopLevel {
		selectTopLevel = "s.toplevel"
		unnestArgs += ", $4::BOOL[]"
		unnestColumns = ", toplevel"
		joinTopLevel = "\n      AND s.toplevel = wanted.toplevel"
		args = append(args, pq.Array(topLevels))
	}
	query = fmt.Sprintf(query, selectTopLevel, caps.qualify("pg_stat_statements"), unnestArgs, unnestColumns, joinTopLevel)
	rows, err := c.client.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("unable to resolve pg_stat_statements query text: %w", err)
	}
	defer rows.Close()

	texts := make(map[queryStatsKey]string, len(keys))
	for rows.Next() {
		var queryID, rawQuery, queryText string
		var databaseID, userID int64
		var topLevel bool
		if err := rows.Scan(&queryID, &databaseID, &userID, &topLevel, &rawQuery, &queryText); err != nil {
			return nil, fmt.Errorf("unable to scan pg_stat_statements query text: %w", err)
		}
		key := queryStatsKey{
			queryID:     parseQueryID(queryID),
			database:    databaseID,
			user:        userID,
			topLevel:    topLevel,
			hasTopLevel: hasTopLevel,
		}
		if strings.HasPrefix(rawQuery, otelIgnorePrefix) {
			texts[key] = excludedQueryText
			continue
		}
		texts[key] = queryText
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("unable to iterate pg_stat_statements query text: %w", err)
	}
	return texts, nil
}

type BufferHit struct {
	dbName string
	hits   int64
}

func (c *postgreSQLClient) getBufferHit(ctx context.Context, sel databaseSelection) ([]BufferHit, error) {
	// pg_stat_database has one row per database, so this must respect the
	// selection: it previously emitted a point for every database on the
	// server regardless of `databases` and `exclude_databases`.
	query, args := sel.appendDatnameFilter("SELECT datname, blks_hit FROM pg_stat_database", "datname", false)

	rows, err := c.client.QueryContext(ctx, query+";", args...)
	if err != nil {
		return nil, fmt.Errorf("unable to query pg_stat_database:: %w", err)
	}

	defer rows.Close()

	var bh []BufferHit
	var errors error

	for rows.Next() {
		var dbname sql.NullString
		var hits sql.NullInt64

		err = rows.Scan(&dbname, &hits)
		if err != nil {
			errors = multierr.Append(errors, err)
			continue
		}
		bh = append(bh, BufferHit{
			dbName: dbname.String,
			hits:   hits.Int64,
		})
	}
	return bh, errors
}

func (c *postgreSQLClient) getVersionString(ctx context.Context) (string, error) {
	var version string
	err := c.client.QueryRowContext(ctx, "SHOW server_version").Scan(&version)
	if err != nil {
		return "", fmt.Errorf("failed to get PostgreSQL version: %w", err)
	}

	return version, nil
}

func (c *postgreSQLClient) getLatestWalAgeSeconds(ctx context.Context) (int64, error) {
	query := `SELECT
	coalesce(last_archived_time, CURRENT_TIMESTAMP) AS last_archived_wal,
	CURRENT_TIMESTAMP
	FROM pg_stat_archiver;
	`
	row := c.client.QueryRowContext(ctx, query)
	var lastArchivedWal, currentInstanceTime time.Time
	err := row.Scan(&lastArchivedWal, &currentInstanceTime)
	if err != nil {
		return 0, err
	}

	if lastArchivedWal.Equal(currentInstanceTime) {
		return 0, errNoLastArchive
	}

	age := int64(currentInstanceTime.Sub(lastArchivedWal).Seconds())
	return age, nil
}

func (c *postgreSQLClient) listDatabases(ctx context.Context) ([]string, error) {
	// Only databases this role can actually open a connection to.
	//
	// datallowconn alone is not enough. On AWS RDS the rdsadmin database has
	// datallowconn = true and is blocked by ACL instead, so a filter on
	// datallowconn still returns it and every per-database connection attempt
	// fails, once per database per scrape, filling the customer's server log
	// with authentication rejections. has_database_privilege is the predicate
	// that actually matches what the server will permit, and it covers the
	// equivalent databases on other platforms - azure_maintenance,
	// cloudsqladmin, alloydbadmin - without hardcoding a list of vendor names
	// that would need extending for every new provider.
	//
	// Filtering here rather than after the fact also means these databases
	// never consume connection budget.
	query := `SELECT datname FROM pg_database
	WHERE datistemplate = false
	  AND datallowconn
	  AND has_database_privilege(oid, 'CONNECT');`
	rows, err := c.client.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var databases []string
	for rows.Next() {
		var database string
		if err := rows.Scan(&database); err != nil {
			return nil, err
		}

		databases = append(databases, database)
	}
	return databases, nil
}

func (c *postgreSQLClient) getVersion(ctx context.Context) (string, error) {
	query := "SHOW server_version;"
	row := c.client.QueryRowContext(ctx, query)
	var version string
	err := row.Scan(&version)
	return version, err
}

func parseMajorVersion(ver string) (int, error) {
	parts := strings.Split(ver, ".")
	if len(parts) < 2 {
		return 0, fmt.Errorf("unexpected version string: %s", ver)
	}

	return strconv.Atoi(parts[0])
}

func tableKey(database, schema, table string) tableIdentifier {
	return tableIdentifier(fmt.Sprintf("%s|%s|%s", database, schema, table))
}

func indexKey(database, schema, table, index string) indexIdentifer {
	return indexIdentifer(fmt.Sprintf("%s|%s|%s|%s", database, schema, table, index))
}

func functionKey(database, schema, function string) functionIdentifer {
	return functionIdentifer(fmt.Sprintf("%s|%s|%s", database, schema, function))
}

//go:embed templates/querySampleTemplate.tmpl
var querySampleTemplate string

// Parsed once at startup rather than on every scrape. The template text is a
// compile-time constant, so re-parsing it per scrape rebuilt the same parse
// tree every ten seconds. The per-scrape conditionals remain template
// variables, so the rendered SQL is unaffected.
var querySampleTemplateParsed = template.Must(
	template.New("querySample").Option("missingkey=error").Parse(querySampleTemplate))

func (c *postgreSQLClient) getQuerySamples(ctx context.Context, limit int64, newestQueryTimestamp float64, sel databaseSelection, logger *zap.Logger) ([]map[string]any, float64, error) {
	version, err := c.getVersion(ctx)
	if err != nil {
		return nil, newestQueryTimestamp, fmt.Errorf("failed to get PostgreSQL version: %w", err)
	}
	major, err := parseMajorVersion(version)
	if err != nil {
		return nil, newestQueryTimestamp, fmt.Errorf("failed to parse PostgreSQL version: %w", err)
	}

	buf := bytes.Buffer{}

	// Applied before LIMIT for the same reason as the top-query path. The
	// sample query has no ORDER BY, so which rows survive the cap is already
	// planner-dependent; filtering first at least ensures the surviving rows
	// are in scope.
	databasePredicate, args := sel.datnamePredicate("datname", 1)

	if err := querySampleTemplateParsed.Execute(&buf, map[string]any{
		"limit":                limit,
		"newestQueryTimestamp": newestQueryTimestamp,
		"hasQueryID":           major >= 14,
		"databasePredicate":    databasePredicate,
	}); err != nil {
		logger.Error("failed to execute template", zap.Error(err))
		return []map[string]any{}, newestQueryTimestamp, fmt.Errorf("failed executing template: %w", err)
	}

	// Prepend the ignore prefix manually since we unwrap the DB here
	wrappedDb := sqlquery.NewDbClient(sqlquery.DbWrapper{Db: c.client.Unwrap()}, otelIgnorePrefix+buf.String(), logger, sqlquery.TelemetryConfig{})

	rows, err := wrappedDb.QueryRows(ctx, args...)
	if err != nil {
		if !errors.Is(err, sqlquery.ErrNullValueWarning) {
			logger.Error("failed getting log rows", zap.Error(err))
			return []map[string]any{}, newestQueryTimestamp, fmt.Errorf("getQuerySamples failed getting log rows: %w", err)
		}
		// in case the sql returned rows contains null value, we just log a warning and continue
		logger.Warn("problems encountered getting log rows", zap.Error(err))
	}

	errs := make([]error, 0)
	finalAttributes := make([]map[string]any, 0)
	propagator := propagation.TraceContext{}
	for _, row := range rows {
		if row[querySampleColumnQuery] == insufficientPrivilegeQuerySampleText {
			logger.Warn("skipping query sample due to insufficient privileges")
			errs = append(errs, errors.New("skipping query sample due to insufficient privileges"))
			continue
		}
		// Defense-in-depth: skip collector's own queries if they slip through the SQL filter
		if strings.Contains(row[querySampleColumnQuery], "otel-collector-ignore") {
			continue
		}
		currentAttributes := make(map[string]any)
		var traceCtx context.Context
		querySampleSimpleColumns := []string{
			querySampleColumnClientHostname,
			querySampleColumnQueryStart,
			querySampleColumnWaitEventType,
			querySampleColumnWaitEvent,
			querySampleColumnQueryID,
			querySampleColumnState,
			querySampleColumnStateChange,
			querySampleColumnApplicationName,
			querySampleColumnBackendType,
			querySampleColumnXactStart,
		}

		for _, col := range querySampleSimpleColumns {
			currentAttributes[dbAttributePrefix+col] = row[col]
			if col == querySampleColumnApplicationName && row[col] != "" {
				// Use a background context so we don't accidentally inherit cancellation or span context
				// from the scrape context; the only trace linkage should come from the extracted traceparent.
				ctxFromQuery := propagator.Extract(context.Background(), propagation.MapCarrier{
					traceparentCarrierKey: row[col],
				})

				if trace.SpanContextFromContext(ctxFromQuery).IsValid() {
					traceCtx = ctxFromQuery
				}
			}
		}

		if traceCtx != nil {
			currentAttributes[querySampleTraceContextKey] = traceCtx
		}

		clientPort := int64(0)
		if row[querySampleColumnClientPort] != "" {
			clientPort, err = strconv.ParseInt(row[querySampleColumnClientPort], 10, 64)
			if err != nil {
				logger.Warn("failed to convert client_port to int", zap.Error(err))
				errs = append(errs, err)
			}
		}
		pid := int64(0)
		if row[querySampleColumnPID] != "" {
			pid, err = strconv.ParseInt(row[querySampleColumnPID], 10, 64)
			if err != nil {
				logger.Warn("failed to convert pid to int64", zap.Error(err))
				errs = append(errs, err)
			}
		}
		backendXid := int64(0)
		if row[querySampleColumnBackendXid] != "" {
			backendXid, err = strconv.ParseInt(row[querySampleColumnBackendXid], 10, 64)
			if err != nil {
				logger.Warn("failed to convert backend_xid to int64", zap.Error(err))
				errs = append(errs, err)
			}
		}
		_queryStartTimestamp := float64(0)
		if row[querySampleColumnQueryStartTimestamp] != "" {
			_queryStartTimestamp, err = strconv.ParseFloat(row[querySampleColumnQueryStartTimestamp], 64)
			if err != nil {
				logger.Warn("failed to convert _query_start_timestamp", zap.Error(err))
				errs = append(errs, err)
			}
		}
		newestQueryTimestamp = math.Max(newestQueryTimestamp, _queryStartTimestamp)

		duration := float64(0)
		if row[querySampleColumnDurationMilliseconds] != "" {
			duration, err = strconv.ParseFloat(row[querySampleColumnDurationMilliseconds], 64)
			if err != nil {
				logger.Warn("failed to convert duration", zap.Error(err))
				errs = append(errs, err)
			}
		}

		rawQuery := row[querySampleColumnQuery]

		// Extract comments before obfuscation (obfuscation strips them).
		// The marker pre-check keeps the regex off statements that cannot
		// contain a comment; see hasCommentMarker.
		comments := extractSQLCommentsFast(rawQuery)
		if len(comments) > 0 {
			currentAttributes["db.query.comment"] = strings.Join(comments, "; ")
			// If no trace context was found in application_name, try SQL comments.
			if traceCtx == nil {
				for _, c := range comments {
					tp := extractTraceparentValue(c)
					if tp == "" {
						continue
					}
					ctxFromComment := propagator.Extract(context.Background(), propagation.MapCarrier{
						traceparentCarrierKey: tp,
					})
					if trace.SpanContextFromContext(ctxFromComment).IsValid() {
						traceCtx = ctxFromComment
						currentAttributes[querySampleTraceContextKey] = traceCtx
						break
					}
				}
			}
		}

		obfuscated, err := obfuscateSQL(rawQuery)
		if err != nil {
			logger.Warn("failed to obfuscate query", zap.String("query", rawQuery))
			obfuscated = ""
		}

		tables := extractTablesFromQuery(rawQuery)
		currentAttributes["db.query.tables"] = strings.Join(tables, ",")
		currentAttributes[dbAttributePrefix+querySampleColumnBackendXid] = backendXid
		currentAttributes[dbAttributePrefix+querySampleColumnBlockingPids] = parseBlockingPids(row[querySampleColumnBlockingPids], logger)
		currentAttributes["event.type"] = "query_sample"
		currentAttributes[dbAttributePrefix+querySampleColumnPID] = pid
		currentAttributes[string(semconv.NetworkPeerPortKey)] = clientPort
		currentAttributes[string(semconv.NetworkPeerAddressKey)] = row[querySampleColumnClientAddr]
		currentAttributes[string(semconv.DBQueryTextKey)] = obfuscated
		currentAttributes[string(semconv.DBNamespaceKey)] = row[querySampleColumnDatname]
		currentAttributes[string(semconv.UserNameKey)] = row[querySampleColumnUsename]
		currentAttributes[postgresqlTotalExecTimeAttributeName] = duration
		finalAttributes = append(finalAttributes, currentAttributes)
	}

	return finalAttributes, newestQueryTimestamp, errors.Join(errs...)
}

// parseBlockingPids converts a Postgres int[] textual representation
// (e.g. "{12345,67890}", "{}", or "") into a sorted []any of int64 values.
// The result is sorted ascending so callers can build deterministic dedup keys.
// Malformed entries are skipped with a warning; the function never returns nil.
func parseBlockingPids(value string, logger *zap.Logger) []any {
	value = strings.TrimSpace(value)
	if value == "" || value == "{}" {
		return []any{}
	}
	if !strings.HasPrefix(value, "{") || !strings.HasSuffix(value, "}") {
		logger.Warn("unexpected blocking_pids format", zap.String("value", value))
		return []any{}
	}
	inner := value[1 : len(value)-1]
	if inner == "" {
		return []any{}
	}
	parts := strings.Split(inner, ",")
	pids := make([]int64, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			logger.Warn("failed to parse blocking_pids element", zap.String("value", p), zap.Error(err))
			continue
		}
		pids = append(pids, n)
	}
	sort.Slice(pids, func(i, j int) bool { return pids[i] < pids[j] })
	out := make([]any, len(pids))
	for i, v := range pids {
		out[i] = v
	}
	return out
}

//go:embed templates/topQueryTemplate.tmpl
var topQueryTemplate string

// Parsed once at startup; see querySampleTemplateParsed.
var topQueryTemplateParsed = template.Must(
	template.New("topQuery").Option("missingkey=error").Parse(topQueryTemplate))

// getTopQuery implements client.
//
// Rows are scanned into typed fields rather than the generic string-map
// scanner, and enrichment that only the emitted rows need - obfuscation,
// comment extraction and trace-context parsing - is left to the caller to
// apply after candidate selection. See query_log_rows.go for why.
func (c *postgreSQLClient) getTopQuery(ctx context.Context, limit int64, sel databaseSelection, logger *zap.Logger) ([]topQueryStatRow, error) {
	// The column names here follow the extension version, not the server
	// version. Extension 1.11, which CREATE EXTENSION installs on PostgreSQL
	// 17, renamed blk_read_time/blk_write_time to shared_blk_read_time and
	// shared_blk_write_time; selecting the old names there fails the entire
	// top-query path with `column "blk_read_time" does not exist`.
	caps, err := c.statementCapabilities(ctx)
	if err != nil {
		return nil, err
	}

	buf := bytes.Buffer{}

	orderByExecTimeCol := "total_time"
	if caps.hasExecTimeColumns() {
		orderByExecTimeCol = "total_exec_time"
	}

	// The predicate goes inside WHERE, before ORDER BY and LIMIT, so an
	// unselected database with high query volume cannot consume the candidate
	// limit before selected rows are considered.
	//
	// The column is pg_database.datname from the LEFT JOIN, which is NULL for a
	// statement whose database has been dropped.
	databasePredicate, args := sel.datnamePredicate("pg_database.datname", 1)

	if err := topQueryTemplateParsed.Execute(&buf, map[string]any{
		"limit":               limit,
		"hasExecTimeColumns":  caps.hasExecTimeColumns(),
		"hasSharedBlkTimings": caps.hasSharedBlkTimings(),
		"hasTopLevel":         caps.hasTopLevel(),
		"hasStatsSince":       caps.hasStatsSince(),
		"statementsView":      caps.qualify("pg_stat_statements"),
		"orderByExecTimeCol":  orderByExecTimeCol,
		"databasePredicate":   databasePredicate,
	}); err != nil {
		logger.Error("failed to execute template", zap.Error(err))
		return nil, fmt.Errorf("failed executing template: %w", err)
	}

	// c.client is the IgnoredDB wrapper, which prepends the ignore prefix
	// itself, so the statement is passed through unprefixed here.
	sqlRows, err := c.client.QueryContext(ctx, buf.String(), args...)
	if err != nil {
		logger.Error("failed getting log rows", zap.Error(err))
		return nil, fmt.Errorf("getTopQuery failed getting log rows: %w", err)
	}
	defer sqlRows.Close()

	// One row struct and one destination slice for the whole result set. Every
	// scan overwrites the same fields, and each row is copied into the output
	// slice by value, so no destination is shared between retained rows.
	var scratch topQueryStatRow
	dest := scratch.scanDest()

	// The server never returns more than LIMIT rows, so the candidate slice can
	// be sized exactly once instead of growing by repeated append.
	rows := make([]topQueryStatRow, 0, limit)
	for sqlRows.Next() {
		if err := sqlRows.Scan(dest...); err != nil {
			// A row that cannot be decoded is skipped rather than failing the
			// scrape, matching the previous behavior where a bad value became
			// a warning and a zero.
			logger.Warn("failed to scan top query row", zap.Error(err))
			continue
		}
		rows = append(rows, scratch)
	}
	// An error that ends iteration leaves Next returning false exactly as a
	// completed result set does, so without this check a driver or network
	// failure part way through is a silent short read.
	if err := sqlRows.Err(); err != nil {
		logger.Error("failed iterating top query rows", zap.Error(err))
		return nil, fmt.Errorf("getTopQuery failed iterating log rows: %w", err)
	}

	return rows, nil
}

// topQueryEnrichment is everything a selected top-query row needs that is not
// a counter delta or a plain column: the obfuscated text, the raw text EXPLAIN
// needs, the comment string and any trace context parsed out of it.
type topQueryEnrichment struct {
	obfuscated string
	rawQuery   string
	comment    string
	traceCtx   context.Context
}

// enrichTopQueryRow performs the work that only emitted rows need: obfuscating
// the statement, scanning it for comments and parsing a W3C trace context out
// of them.
//
// This used to run during decoding, for every candidate row, whether or not the
// row was ever emitted. At the defaults, where top_n_query equals
// max_rows_per_query, every candidate is selected and it runs as often as
// before - the saving there comes from the comment pre-check, not from the
// deferral. In a low-N configuration it runs for N rows instead of
// max_rows_per_query of them.
//
// The result is a struct rather than an attribute map: the caller passes each
// field to a positional emit call, so building a map would allocate the map
// plus a key string per entry for values that are read once, immediately.
func enrichTopQueryRow(row *topQueryStatRow, logger *zap.Logger) topQueryEnrichment {
	out := topQueryEnrichment{rawQuery: row.query.String}

	if comments := extractSQLCommentsFast(out.rawQuery); len(comments) > 0 {
		out.comment = strings.Join(comments, "; ")
		propagator := propagation.TraceContext{}
		for _, comment := range comments {
			tp := extractTraceparentValue(comment)
			if tp == "" {
				continue
			}
			ctxFromComment := propagator.Extract(context.Background(), propagation.MapCarrier{
				traceparentCarrierKey: tp,
			})
			if trace.SpanContextFromContext(ctxFromComment).IsValid() {
				out.traceCtx = ctxFromComment
				break
			}
		}
	}

	obfuscated, err := obfuscateSQL(out.rawQuery)
	if err != nil {
		logger.Error("failed to obfuscate query", zap.String("query", out.rawQuery))
		obfuscated = ""
	}
	out.obfuscated = obfuscated

	return out
}
