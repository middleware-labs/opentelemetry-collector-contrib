// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package postgresqlreceiver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/tj/assert"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/receiver/receivertest"
	"go.uber.org/zap"

	"github.com/open-telemetry/opentelemetry-collector-contrib/internal/common/testutil"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/golden"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/pdatatest/plogtest"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/pdatatest/pmetrictest"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/postgresqlreceiver/internal/metadata"
)

func TestUnsuccessfulScrape(t *testing.T) {
	factory := NewFactory()
	cfg := factory.CreateDefaultConfig().(*Config)
	cfg.Endpoint = "fake:11111"

	scraper := newPostgreSQLScraper(receivertest.NewNopSettings(metadata.Type), cfg, newDefaultClientFactory(cfg), newStatementStateCache(1), newTTLCache[queryPlanKey, string](1, time.Second))

	actualMetrics, err := scraper.scrape(t.Context())
	require.Error(t, err)

	require.NoError(t, pmetrictest.CompareMetrics(pmetric.NewMetrics(), actualMetrics))
}

func TestScraper(t *testing.T) {
	factory := new(mockClientFactory)
	factory.initMocks([]string{"otel"})

	runTest := func(separateSchemaAttr bool, file string) {
		defer testutil.SetFeatureGateForTest(t, separateSchemaAttrGate, separateSchemaAttr)()

		cfg := createDefaultConfig().(*Config)
		cfg.Databases = []string{"otel"}
		cfg.Metrics.PostgresqlWalDelay.Enabled = true
		cfg.Metrics.PostgresqlDeadlocks.Enabled = true
		cfg.Metrics.PostgresqlTempFiles.Enabled = true
		cfg.Metrics.PostgresqlTempIo.Enabled = true
		cfg.Metrics.PostgresqlTupUpdated.Enabled = true
		cfg.Metrics.PostgresqlTupReturned.Enabled = true
		cfg.Metrics.PostgresqlTupFetched.Enabled = true
		cfg.Metrics.PostgresqlTupInserted.Enabled = true
		cfg.Metrics.PostgresqlTupDeleted.Enabled = true
		cfg.Metrics.PostgresqlBlksHit.Enabled = true
		cfg.Metrics.PostgresqlBlksRead.Enabled = true
		cfg.Metrics.PostgresqlSequentialScans.Enabled = true
		cfg.Metrics.PostgresqlDatabaseLocks.Enabled = true

		scraper := newPostgreSQLScraper(receivertest.NewNopSettings(metadata.Type), cfg, factory, newStatementStateCache(1), newTTLCache[queryPlanKey, string](1, time.Second))

		actualMetrics, err := scraper.scrape(t.Context())
		require.NoError(t, err)

		expectedFile := filepath.Join("testdata", "scraper", "otel", file)
		expectedMetrics, err := golden.ReadMetrics(expectedFile)
		require.NoError(t, err)

		require.NoError(t, pmetrictest.CompareMetrics(expectedMetrics, actualMetrics, pmetrictest.IgnoreResourceAttributeValue("service.instance.id"), pmetrictest.IgnoreResourceMetricsOrder(),
			pmetrictest.IgnoreMetricDataPointsOrder(), pmetrictest.IgnoreStartTimestamp(), pmetrictest.IgnoreTimestamp()))
	}

	// These expectations omit postgresql.database.locks and the postgresql.rows_*
	// family. Both are read from the maintenance connection but describe only
	// the `postgres` database, which this configuration does not select, so they
	// are no longer collected. The unrestricted tests below still expect them.
	runTest(true, "expected_scoped_schemaattr.yaml")
	runTest(false, "expected_scoped.yaml")
}

func TestScraperNoDatabaseSingle(t *testing.T) {
	factory := new(mockClientFactory)
	factory.initMocks([]string{"otel"})

	runTest := func(separateSchemaAttr bool, file, fileDefault string) {
		defer testutil.SetFeatureGateForTest(t, separateSchemaAttrGate, separateSchemaAttr)()

		cfg := createDefaultConfig().(*Config)

		// Validate expected default config values and then enable all metrics
		require.False(t, cfg.Metrics.PostgresqlWalDelay.Enabled)
		cfg.Metrics.PostgresqlWalDelay.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlDeadlocks.Enabled)
		cfg.Metrics.PostgresqlDeadlocks.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTempFiles.Enabled)
		cfg.Metrics.PostgresqlTempFiles.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTempIo.Enabled)
		cfg.Metrics.PostgresqlTempIo.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupUpdated.Enabled)
		cfg.Metrics.PostgresqlTupUpdated.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupReturned.Enabled)
		cfg.Metrics.PostgresqlTupReturned.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupFetched.Enabled)
		cfg.Metrics.PostgresqlTupFetched.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupInserted.Enabled)
		cfg.Metrics.PostgresqlTupInserted.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupDeleted.Enabled)
		cfg.Metrics.PostgresqlTupDeleted.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlBlksHit.Enabled)
		cfg.Metrics.PostgresqlBlksHit.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlBlksRead.Enabled)
		cfg.Metrics.PostgresqlBlksRead.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlSequentialScans.Enabled)
		cfg.Metrics.PostgresqlSequentialScans.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlDatabaseLocks.Enabled)
		cfg.Metrics.PostgresqlDatabaseLocks.Enabled = true

		scraper := newPostgreSQLScraper(receivertest.NewNopSettings(metadata.Type), cfg, factory, newStatementStateCache(1), newTTLCache[queryPlanKey, string](1, time.Second))
		actualMetrics, err := scraper.scrape(t.Context())
		require.NoError(t, err)

		expectedFile := filepath.Join("testdata", "scraper", "otel", file)
		expectedMetrics, err := golden.ReadMetrics(expectedFile)
		require.NoError(t, err)

		require.NoError(t, pmetrictest.CompareMetrics(expectedMetrics, actualMetrics, pmetrictest.IgnoreResourceAttributeValue("service.instance.id"), pmetrictest.IgnoreResourceMetricsOrder(),
			pmetrictest.IgnoreMetricDataPointsOrder(), pmetrictest.IgnoreStartTimestamp(), pmetrictest.IgnoreTimestamp()))

		cfg.Metrics.PostgresqlWalDelay.Enabled = false
		cfg.Metrics.PostgresqlDeadlocks.Enabled = false
		cfg.Metrics.PostgresqlTempFiles.Enabled = false
		cfg.Metrics.PostgresqlTempIo.Enabled = false
		cfg.Metrics.PostgresqlTupUpdated.Enabled = false
		cfg.Metrics.PostgresqlTupReturned.Enabled = false
		cfg.Metrics.PostgresqlTupFetched.Enabled = false
		cfg.Metrics.PostgresqlTupInserted.Enabled = false
		cfg.Metrics.PostgresqlTupDeleted.Enabled = false
		cfg.Metrics.PostgresqlBlksHit.Enabled = false
		cfg.Metrics.PostgresqlBlksRead.Enabled = false
		cfg.Metrics.PostgresqlSequentialScans.Enabled = false
		cfg.Metrics.PostgresqlDatabaseLocks.Enabled = false

		scraper = newPostgreSQLScraper(receivertest.NewNopSettings(metadata.Type), cfg, factory, newStatementStateCache(1), newTTLCache[queryPlanKey, string](1, time.Second))
		actualMetrics, err = scraper.scrape(t.Context())
		require.NoError(t, err)

		expectedFile = filepath.Join("testdata", "scraper", "otel", fileDefault)
		expectedMetrics, err = golden.ReadMetrics(expectedFile)
		require.NoError(t, err)

		require.NoError(t, pmetrictest.CompareMetrics(expectedMetrics, actualMetrics, pmetrictest.IgnoreResourceAttributeValue("service.instance.id"), pmetrictest.IgnoreResourceMetricsOrder(),
			pmetrictest.IgnoreMetricDataPointsOrder(), pmetrictest.IgnoreStartTimestamp(), pmetrictest.IgnoreTimestamp()))
	}

	runTest(true, "expected_schemaattr.yaml", "expected_default_metrics_schemaattr.yaml")
	runTest(false, "expected.yaml", "expected_default_metrics.yaml")
}

func TestScraperNoDatabaseMultipleWithoutPreciseLag(t *testing.T) {
	factory := mockClientFactory{}
	factory.initMocks([]string{"otel", "open", "telemetry"})

	runTest := func(separateSchemaAttr bool, file string) {
		defer testutil.SetFeatureGateForTest(t, separateSchemaAttrGate, separateSchemaAttr)()
		defer testutil.SetFeatureGateForTest(t, preciseLagMetricsFg, false)()

		cfg := createDefaultConfig().(*Config)

		// Validate expected default config values and then enable all metrics except wal delay
		require.False(t, cfg.Metrics.PostgresqlWalDelay.Enabled)
		require.False(t, cfg.Metrics.PostgresqlDeadlocks.Enabled)
		cfg.Metrics.PostgresqlDeadlocks.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTempFiles.Enabled)
		cfg.Metrics.PostgresqlTempFiles.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTempIo.Enabled)
		cfg.Metrics.PostgresqlTempIo.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupUpdated.Enabled)
		cfg.Metrics.PostgresqlTupUpdated.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupReturned.Enabled)
		cfg.Metrics.PostgresqlTupReturned.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupFetched.Enabled)
		cfg.Metrics.PostgresqlTupFetched.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupInserted.Enabled)
		cfg.Metrics.PostgresqlTupInserted.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupDeleted.Enabled)
		cfg.Metrics.PostgresqlTupDeleted.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlBlksHit.Enabled)
		cfg.Metrics.PostgresqlBlksHit.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlBlksRead.Enabled)
		cfg.Metrics.PostgresqlBlksRead.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlSequentialScans.Enabled)
		cfg.Metrics.PostgresqlSequentialScans.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlDatabaseLocks.Enabled)
		cfg.Metrics.PostgresqlDatabaseLocks.Enabled = true
		scraper := newPostgreSQLScraper(receivertest.NewNopSettings(metadata.Type), cfg, &factory, newStatementStateCache(1), newTTLCache[queryPlanKey, string](1, time.Second))

		actualMetrics, err := scraper.scrape(t.Context())
		require.NoError(t, err)

		expectedFile := filepath.Join("testdata", "scraper", "multiple", file)
		expectedMetrics, err := golden.ReadMetrics(expectedFile)
		require.NoError(t, err)

		require.NoError(t, pmetrictest.CompareMetrics(expectedMetrics, actualMetrics, pmetrictest.IgnoreResourceAttributeValue("service.instance.id"), pmetrictest.IgnoreResourceMetricsOrder(),
			pmetrictest.IgnoreMetricDataPointsOrder(), pmetrictest.IgnoreStartTimestamp(), pmetrictest.IgnoreTimestamp()))
	}

	runTest(true, "expected_imprecise_lag_schemaattr.yaml")
	runTest(false, "expected_imprecise_lag.yaml")
}

func TestScraperNoDatabaseMultiple(t *testing.T) {
	factory := mockClientFactory{}
	factory.initMocks([]string{"otel", "open", "telemetry"})

	runTest := func(separateSchemaAttr bool, file string) {
		defer testutil.SetFeatureGateForTest(t, separateSchemaAttrGate, separateSchemaAttr)()

		cfg := createDefaultConfig().(*Config)

		// Validate expected default config values and then enable all metrics
		require.False(t, cfg.Metrics.PostgresqlWalDelay.Enabled)
		cfg.Metrics.PostgresqlWalDelay.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlDeadlocks.Enabled)
		cfg.Metrics.PostgresqlDeadlocks.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTempFiles.Enabled)
		cfg.Metrics.PostgresqlTempFiles.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTempIo.Enabled)
		cfg.Metrics.PostgresqlTempIo.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupUpdated.Enabled)
		cfg.Metrics.PostgresqlTupUpdated.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupReturned.Enabled)
		cfg.Metrics.PostgresqlTupReturned.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupFetched.Enabled)
		cfg.Metrics.PostgresqlTupFetched.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupInserted.Enabled)
		cfg.Metrics.PostgresqlTupInserted.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupDeleted.Enabled)
		cfg.Metrics.PostgresqlTupDeleted.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlBlksHit.Enabled)
		cfg.Metrics.PostgresqlBlksHit.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlBlksRead.Enabled)
		cfg.Metrics.PostgresqlBlksRead.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlSequentialScans.Enabled)
		cfg.Metrics.PostgresqlSequentialScans.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlDatabaseLocks.Enabled)
		cfg.Metrics.PostgresqlDatabaseLocks.Enabled = true
		scraper := newPostgreSQLScraper(receivertest.NewNopSettings(metadata.Type), cfg, &factory, newStatementStateCache(1), newTTLCache[queryPlanKey, string](1, time.Second))

		actualMetrics, err := scraper.scrape(t.Context())
		require.NoError(t, err)

		expectedFile := filepath.Join("testdata", "scraper", "multiple", file)
		expectedMetrics, err := golden.ReadMetrics(expectedFile)
		require.NoError(t, err)
		fmt.Println(actualMetrics.ResourceMetrics())
		require.NoError(t, pmetrictest.CompareMetrics(expectedMetrics, actualMetrics, pmetrictest.IgnoreResourceAttributeValue("service.instance.id"), pmetrictest.IgnoreResourceMetricsOrder(),
			pmetrictest.IgnoreMetricDataPointsOrder(), pmetrictest.IgnoreStartTimestamp(), pmetrictest.IgnoreTimestamp()))
	}

	runTest(true, "expected_schemaattr.yaml")
	runTest(false, "expected.yaml")
}

func TestScraperWithResourceAttributeFeatureGate(t *testing.T) {
	factory := mockClientFactory{}
	factory.initMocks([]string{"otel", "open", "telemetry"})

	runTest := func(separateSchemaAttr bool, file string) {
		defer testutil.SetFeatureGateForTest(t, separateSchemaAttrGate, separateSchemaAttr)()

		cfg := createDefaultConfig().(*Config)

		// Validate expected default config values and then enable all metrics
		require.False(t, cfg.Metrics.PostgresqlWalDelay.Enabled)
		cfg.Metrics.PostgresqlWalDelay.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlDeadlocks.Enabled)
		cfg.Metrics.PostgresqlDeadlocks.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTempFiles.Enabled)
		cfg.Metrics.PostgresqlTempFiles.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTempIo.Enabled)
		cfg.Metrics.PostgresqlTempIo.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupUpdated.Enabled)
		cfg.Metrics.PostgresqlTupUpdated.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupReturned.Enabled)
		cfg.Metrics.PostgresqlTupReturned.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupFetched.Enabled)
		cfg.Metrics.PostgresqlTupFetched.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupInserted.Enabled)
		cfg.Metrics.PostgresqlTupInserted.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupDeleted.Enabled)
		cfg.Metrics.PostgresqlTupDeleted.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlBlksHit.Enabled)
		cfg.Metrics.PostgresqlBlksHit.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlBlksRead.Enabled)
		cfg.Metrics.PostgresqlBlksRead.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlSequentialScans.Enabled)
		cfg.Metrics.PostgresqlSequentialScans.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlDatabaseLocks.Enabled)
		cfg.Metrics.PostgresqlDatabaseLocks.Enabled = true

		scraper := newPostgreSQLScraper(receivertest.NewNopSettings(metadata.Type), cfg, &factory, newStatementStateCache(1), newTTLCache[queryPlanKey, string](1, time.Second))

		actualMetrics, err := scraper.scrape(t.Context())
		require.NoError(t, err)

		expectedFile := filepath.Join("testdata", "scraper", "multiple", file)
		expectedMetrics, err := golden.ReadMetrics(expectedFile)
		require.NoError(t, err)

		require.NoError(t, pmetrictest.CompareMetrics(expectedMetrics, actualMetrics, pmetrictest.IgnoreResourceAttributeValue("service.instance.id"), pmetrictest.IgnoreResourceMetricsOrder(),
			pmetrictest.IgnoreMetricDataPointsOrder(), pmetrictest.IgnoreStartTimestamp(), pmetrictest.IgnoreTimestamp()))
	}

	runTest(true, "expected_schemaattr.yaml")
	runTest(false, "expected.yaml")
}

func TestScraperWithResourceAttributeFeatureGateSingle(t *testing.T) {
	factory := mockClientFactory{}
	factory.initMocks([]string{"otel"})

	runTest := func(separateSchemaAttr bool, file string) {
		defer testutil.SetFeatureGateForTest(t, separateSchemaAttrGate, separateSchemaAttr)()

		cfg := createDefaultConfig().(*Config)

		// Validate expected default config values and then enable all metrics
		require.False(t, cfg.Metrics.PostgresqlWalDelay.Enabled)
		cfg.Metrics.PostgresqlWalDelay.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlDeadlocks.Enabled)
		cfg.Metrics.PostgresqlDeadlocks.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTempFiles.Enabled)
		cfg.Metrics.PostgresqlTempFiles.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTempIo.Enabled)
		cfg.Metrics.PostgresqlTempIo.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupUpdated.Enabled)
		cfg.Metrics.PostgresqlTupUpdated.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupReturned.Enabled)
		cfg.Metrics.PostgresqlTupReturned.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupFetched.Enabled)
		cfg.Metrics.PostgresqlTupFetched.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupInserted.Enabled)
		cfg.Metrics.PostgresqlTupInserted.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlTupDeleted.Enabled)
		cfg.Metrics.PostgresqlTupDeleted.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlBlksHit.Enabled)
		cfg.Metrics.PostgresqlBlksHit.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlBlksRead.Enabled)
		cfg.Metrics.PostgresqlBlksRead.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlSequentialScans.Enabled)
		cfg.Metrics.PostgresqlSequentialScans.Enabled = true
		require.False(t, cfg.Metrics.PostgresqlDatabaseLocks.Enabled)
		cfg.Metrics.PostgresqlDatabaseLocks.Enabled = true
		scraper := newPostgreSQLScraper(receivertest.NewNopSettings(metadata.Type), cfg, &factory, newStatementStateCache(1), newTTLCache[queryPlanKey, string](1, time.Second))

		actualMetrics, err := scraper.scrape(t.Context())
		require.NoError(t, err)

		expectedFile := filepath.Join("testdata", "scraper", "otel", file)
		expectedMetrics, err := golden.ReadMetrics(expectedFile)
		require.NoError(t, err)

		require.NoError(t, pmetrictest.CompareMetrics(expectedMetrics, actualMetrics, pmetrictest.IgnoreResourceAttributeValue("service.instance.id"), pmetrictest.IgnoreResourceMetricsOrder(),
			pmetrictest.IgnoreMetricDataPointsOrder(), pmetrictest.IgnoreStartTimestamp(), pmetrictest.IgnoreTimestamp()))
	}

	runTest(true, "expected_schemaattr.yaml")
	runTest(false, "expected.yaml")
}

func TestScraperExcludeDatabase(t *testing.T) {
	factory := mockClientFactory{}
	factory.initMocks([]string{"otel", "telemetry"})

	runTest := func(separateSchemaAttr bool, file string) {
		defer testutil.SetFeatureGateForTest(t, separateSchemaAttrGate, separateSchemaAttr)()

		cfg := createDefaultConfig().(*Config)
		cfg.ExcludeDatabases = []string{"open"}

		scraper := newPostgreSQLScraper(receivertest.NewNopSettings(metadata.Type), cfg, &factory, newStatementStateCache(1), newTTLCache[queryPlanKey, string](1, time.Second))

		actualMetrics, err := scraper.scrape(t.Context())
		require.NoError(t, err)

		expectedFile := filepath.Join("testdata", "scraper", "multiple", file)
		expectedMetrics, err := golden.ReadMetrics(expectedFile)
		require.NoError(t, err)

		require.NoError(t, pmetrictest.CompareMetrics(expectedMetrics, actualMetrics, pmetrictest.IgnoreResourceAttributeValue("service.instance.id"), pmetrictest.IgnoreResourceMetricsOrder(),
			pmetrictest.IgnoreMetricDataPointsOrder(), pmetrictest.IgnoreStartTimestamp(), pmetrictest.IgnoreTimestamp()))
	}

	runTest(true, "exclude_schemaattr.yaml")
	runTest(false, "exclude.yaml")
}

//go:embed testdata/scraper/query-sample/expectedSql.sql
var expectedScrapeSampleQuery string

var querySampleColumns = []string{
	querySampleColumnDatname,
	querySampleColumnUsename,
	querySampleColumnClientAddr,
	querySampleColumnClientHostname,
	querySampleColumnClientPort,
	querySampleColumnQueryStart,
	querySampleColumnWaitEventType,
	querySampleColumnWaitEvent,
	querySampleColumnQueryID,
	querySampleColumnPID,
	querySampleColumnApplicationName,
	querySampleColumnBlockingPids,
	querySampleColumnQueryStartTimestamp,
	querySampleColumnState,
	querySampleColumnQuery,
	querySampleColumnDurationMilliseconds,
}

func newQuerySampleRows(t *testing.T, values map[string]any) *sqlmock.Rows {
	t.Helper()

	rowValues := make([]driver.Value, len(querySampleColumns))
	for i, col := range querySampleColumns {
		if v, ok := values[col]; ok {
			rowValues[i] = v
			continue
		}
		rowValues[i] = ""
	}

	return sqlmock.NewRows(querySampleColumns).AddRow(rowValues...)
}

func TestScrapeQuerySample(t *testing.T) {
	cfg := createDefaultConfig().(*Config)
	cfg.Databases = []string{}
	cfg.Events.DbServerQuerySample.Enabled = true
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	assert.NoError(t, err)

	defer db.Close()

	factory := mockSimpleClientFactory{
		db: db,
	}

	settings := receivertest.NewNopSettings(metadata.Type)
	logger, err := zap.NewProduction()
	assert.NoError(t, err)
	settings.TelemetrySettings = component.TelemetrySettings{
		Logger: logger,
	}
	scraper := newPostgreSQLScraper(settings, cfg, factory, newStatementStateCache(1), newTTLCache[queryPlanKey, string](1, time.Second))
	scraper.newestQueryTimestamp = 123440.111
	mock.ExpectQuery("/* otel-collector-ignore */ SHOW server_version;").WillReturnRows(
		sqlmock.NewRows([]string{"server_version"}).AddRow("14.0"),
	)
	mock.ExpectQuery("/* otel-collector-ignore */ " + expectedScrapeSampleQuery).WillReturnRows(newQuerySampleRows(t, map[string]any{
		querySampleColumnDatname:              "postgres",
		querySampleColumnUsename:              "otelu",
		querySampleColumnClientAddr:           "11.4.5.14",
		querySampleColumnClientHostname:       "otel",
		querySampleColumnClientPort:           "114514",
		querySampleColumnQueryStart:           "2025-02-12T16:37:54.843+08:00",
		querySampleColumnQueryID:              "123131231231",
		querySampleColumnPID:                  "1450",
		querySampleColumnApplicationName:      "receiver",
		querySampleColumnQueryStartTimestamp:  "123445.123",
		querySampleColumnState:                "idle",
		querySampleColumnQuery:                "select * from pg_stat_activity where id = 32",
		querySampleColumnDurationMilliseconds: "1.2",
	}))
	actualLogs, err := scraper.scrapeQuerySamples(t.Context(), 30)
	assert.NoError(t, err)
	expectedFile := filepath.Join("testdata", "scraper", "query-sample", "expected.yaml")
	// Uncomment line below to re-generate expected logs.
	// golden.WriteLogs(t, expectedFile, actualLogs)
	expectedLogs, err := golden.ReadLogs(expectedFile)
	require.NoError(t, err)
	errs := plogtest.CompareLogs(expectedLogs, actualLogs, plogtest.IgnoreResourceAttributeValue("service.instance.id"), plogtest.IgnoreTimestamp())
	assert.NoError(t, errs)
}

func TestScrapeQuerySampleWithTraceparent(t *testing.T) {
	cfg := createDefaultConfig().(*Config)
	cfg.Databases = []string{}
	cfg.Events.DbServerQuerySample.Enabled = true
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)

	defer db.Close()

	factory := mockSimpleClientFactory{
		db: db,
	}

	settings := receivertest.NewNopSettings(metadata.Type)
	logger, err := zap.NewProduction()
	require.NoError(t, err)
	settings.TelemetrySettings = component.TelemetrySettings{
		Logger: logger,
	}

	scraper := newPostgreSQLScraper(settings, cfg, factory, newStatementStateCache(1), newTTLCache[queryPlanKey, string](1, time.Second))
	scraper.newestQueryTimestamp = 123440.111

	traceparent := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	mock.ExpectQuery("/* otel-collector-ignore */ SHOW server_version;").WillReturnRows(
		sqlmock.NewRows([]string{"server_version"}).AddRow("14.0"),
	)
	mock.ExpectQuery("/* otel-collector-ignore */ " + expectedScrapeSampleQuery).WillReturnRows(newQuerySampleRows(t, map[string]any{
		querySampleColumnDatname:              "postgres",
		querySampleColumnUsename:              "otelu",
		querySampleColumnClientAddr:           "11.4.5.14",
		querySampleColumnClientHostname:       "otel",
		querySampleColumnClientPort:           "114514",
		querySampleColumnQueryStart:           "2025-02-12T16:37:54.843+08:00",
		querySampleColumnQueryID:              "123131231231",
		querySampleColumnPID:                  "1450",
		querySampleColumnApplicationName:      traceparent,
		querySampleColumnQueryStartTimestamp:  "123445.123",
		querySampleColumnState:                "idle",
		querySampleColumnQuery:                "select * from pg_stat_activity where id = 32",
		querySampleColumnDurationMilliseconds: "1.2",
	}))
	actualLogs, err := scraper.scrapeQuerySamples(t.Context(), 30)
	require.NoError(t, err)

	require.Equal(t, 1, actualLogs.ResourceLogs().Len())
	rl := actualLogs.ResourceLogs().At(0)
	require.Equal(t, 1, rl.ScopeLogs().Len())
	sl := rl.ScopeLogs().At(0)
	require.Equal(t, 1, sl.LogRecords().Len())
	lr := sl.LogRecords().At(0)

	require.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", lr.TraceID().String())
	require.Equal(t, "00f067aa0ba902b7", lr.SpanID().String())

	applicationName, ok := lr.Attributes().Get("postgresql.application_name")
	require.True(t, ok)
	require.Equal(t, traceparent, applicationName.Str())
}

//go:embed testdata/scraper/top-query/expectedSql.sql
var expectedScrapeTopQuery string

//go:embed testdata/scraper/top-query/expectedSqlExtension111.sql
var expectedScrapeTopQueryExtension111 string

// expectPgStatStatementsVersion queues the catalog lookup that resolves the
// installed extension version. The statement paths read this instead of the
// server version, because pg_upgrade leaves the extension behind and the two
// can disagree by several releases.
func expectPgStatStatementsVersion(mock sqlmock.Sqlmock, version string) {
	mock.ExpectQuery(pgStatStatementsVersionSQL).
		WillReturnRows(sqlmock.NewRows([]string{"extversion", "quote_ident"}).AddRow(version, "public"))
}

// expectPgStatStatementsVersionRegexp is the same expectation for mocks using
// sqlmock's regexp matcher.
func expectPgStatStatementsVersionRegexp(mock sqlmock.Sqlmock, version string) {
	mock.ExpectQuery(regexp.QuoteMeta(pgStatStatementsVersionSQL)).
		WillReturnRows(sqlmock.NewRows([]string{"extversion", "quote_ident"}).AddRow(version, "public"))
}

const pgStatStatementsVersionSQL = "/* otel-collector-ignore */ SELECT e.extversion, quote_ident(n.nspname)\n\tFROM pg_extension e\n\tJOIN pg_namespace n ON n.oid = e.extnamespace\n\tWHERE e.extname = 'pg_stat_statements'"

//go:embed testdata/scraper/top-query/expectedExplain.sql
var expectedExplain string

func TestScrapeTopQueries(t *testing.T) {
	cfg := createDefaultConfig().(*Config)
	cfg.Databases = []string{}
	cfg.Events.DbServerTopQuery.Enabled = true
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	assert.NoError(t, err)

	defer db.Close()

	factory := mockSimpleClientFactory{
		db: db,
	}

	settings := receivertest.NewNopSettings(metadata.Type)
	logger, err := zap.NewProduction()
	assert.NoError(t, err)
	settings.TelemetrySettings = component.TelemetrySettings{
		Logger: logger,
	}

	// The queryid, as the fixture reports it and as the identity keys on it.
	const queryid = int64(114514)
	const (
		topQueryDatname = "postgres"
		topQueryRolname = "master"
	)

	// Column order matters now: rows are scanned positionally into typed
	// fields, so the fixture lists the projection in template order rather
	// than iterating a map, whose order is random.
	expectedRows := append([]string(nil), benchmarkTopQueryColumns...)
	// Typed values rather than a CSV string: stats_since is NULL on this
	// extension version, and a CSV cell cannot express NULL - it produces an
	// empty string, which fails to scan into a nullable timestamp.
	expectedValues := []driverValue{
		int64(123), // calls
		topQueryDatname,
		int64(1111), // shared_blks_dirtied
		int64(1112), // shared_blks_hit
		int64(1113), // shared_blks_read
		int64(1114), // shared_blks_written
		int64(1115), // temp_blks_read
		int64(1116), // temp_blks_written
		"select * from pg_stat_activity where id = 32",
		queryid, // queryid
		topQueryRolname,
		int64(30),    // rows
		11000.0,      // total_exec_time, milliseconds
		12000.0,      // total_plan_time, milliseconds
		100.0,        // blk_read_time, milliseconds
		200.0,        // blk_write_time, milliseconds
		int64(16384), // dbid
		int64(10),    // userid
		true,         // toplevel
		nil,          // stats_since, NULL below extension 1.11
	}

	scraper := newPostgreSQLScraper(settings, cfg, factory, newStatementStateCache(30), newTTLCache[queryPlanKey, string](1, time.Second))

	// The delta cache is keyed on the identity pg_stat_statements itself uses:
	// the (userid, dbid, queryid, toplevel) tuple the row projects, not the
	// names it joins to and not queryid alone. Seed the previous scrape's
	// cumulative values under that identity so this scrape emits deltas.
	//
	// One entry holds all twelve counters, so there is no way to seed a
	// statement partially: the state is present or it is not.
	priorID := statementIdentity{queryID: queryid, dbID: 16384, userID: 10, topLevel: true}
	scraper.statements.lru.Add(priorID, statementSnapshot{
		counters: statementCounters{
			calls:             120,
			rows:              20,
			sharedBlksDirtied: 1110,
			sharedBlksHit:     1110,
			sharedBlksRead:    1110,
			sharedBlksWritten: 1110,
			tempBlksRead:      1110,
			tempBlksWritten:   1110,
			// Milliseconds, as pg_stat_statements reports them and as the
			// cache now stores them. This scrape reads 11000 and 12000, so the
			// deltas are 1.0 s and 1.0 s.
			totalExecTimeMS: 10000,
			totalPlanTimeMS: 11000,
			// Seeded at zero: the previous scrape saw this statement having
			// done no block I/O, so the whole of this scrape's timing is the
			// interval delta.
			blkReadTimeMS:  0,
			blkWriteTimeMS: 0,
		},
	})

	expectPgStatStatementsVersion(mock, "1.9")
	mock.ExpectQuery(expectedScrapeTopQuery).WillReturnRows(sqlmock.NewRows(expectedRows).AddRow(expectedValues...))
	// Non-parameterized query: explainQuery runs direct EXPLAIN (no version check)
	mock.ExpectQuery(expectedExplain).WillReturnRows(sqlmock.NewRows([]string{"QUERY PLAN"}).AddRow("[{\"Plan\":{\"Node Type\":\"Merge Join\",\"Parallel Aware\":false,\"Async Capable\":false,\"Join Type\":\"Inner\",\"Startup Cost\":0.43,\"Total Cost\":55.27,\"Plan Rows\":290,\"Plan Width\":1675,\"Inner Unique\":\"?\",\"Merge Cond\":\"( e.businessentityid = p.businessentityid )\",\"Plans\":[{\"Node Type\":\"Index Scan\",\"Parent Relationship\":\"Outer\",\"Parallel Aware\":false,\"Async Capable\":false,\"Scan Direction\":\"Forward\",\"Index Name\":\"PK_Employee_BusinessEntityID\",\"Relation Name\":\"employee\",\"Alias\":\"e\",\"Startup Cost\":0.15,\"Total Cost\":21.5,\"Plan Rows\":290,\"Plan Width\":112},{\"Node Type\":\"Index Scan\",\"Parent Relationship\":\"Inner\",\"Parallel Aware\":false,\"Async Capable\":false,\"Scan Direction\":\"Forward\",\"Index Name\":\"PK_Person_BusinessEntityID\",\"Relation Name\":\"person\",\"Alias\":\"p\",\"Startup Cost\":0.29,\"Total Cost\":2261.87,\"Plan Rows\":19972,\"Plan Width\":1563}]}}]"))
	actualLogs, err := scraper.scrapeTopQuery(t.Context(), 31, 32, 33)
	assert.NoError(t, err)
	expectedFile := filepath.Join("testdata", "scraper", "top-query", "expected.yaml")
	expectedLogs, err := golden.ReadLogs(expectedFile)
	require.NoError(t, err)
	// golden.WriteLogs(t, expectedFile, actualLogs)
	errs := plogtest.CompareLogs(expectedLogs, actualLogs, plogtest.IgnoreResourceAttributeValue("service.instance.id"), plogtest.IgnoreTimestamp())
	assert.NoError(t, errs)

	// Verify the cache has updated with the latest counters, under the full
	// identity tuple and as a single entry.
	updated, exists := scraper.statements.lru.Get(priorID)
	assert.True(t, exists)
	assert.Equal(t, int64(123), updated.counters.calls)
	assert.InDelta(t, 11000.0, updated.counters.totalExecTimeMS, 0.001)
	assert.InDelta(t, 12000.0, updated.counters.totalPlanTimeMS, 0.001)

	// Identity is the tuple, so a key that differs in any one component must
	// not resolve to this statement's state. Keyed on queryid alone - which is
	// what allowed rows for the same query under different roles, databases or
	// top-level status to collide - every one of these would have hit.
	for name, other := range map[string]statementIdentity{
		"different database":     {queryID: queryid, dbID: 99999, userID: 10, topLevel: true},
		"different role":         {queryID: queryid, dbID: 16384, userID: 99999, topLevel: true},
		"nested rather than top": {queryID: queryid, dbID: 16384, userID: 10, topLevel: false},
		"queryid alone":          {queryID: queryid},
	} {
		_, hit := scraper.statements.lru.Get(other)
		assert.False(t, hit, "%s must be a distinct cache entry", name)
	}

	// The whole statement is one entry, so a scrape of one statement leaves
	// exactly one.
	assert.Equal(t, 1, scraper.statements.len())
}

func TestCanExplainQuery(t *testing.T) {
	tests := []struct {
		name     string
		query    string
		expected bool
	}{
		// Explainable DML
		{"simple SELECT", "SELECT * FROM users", true},
		{"simple INSERT", "INSERT INTO users (name) VALUES ($1)", true},
		{"simple UPDATE", "UPDATE users SET name = $1 WHERE id = $2", true},
		{"simple DELETE", "DELETE FROM users WHERE id = $1", true},
		{"CTE with WITH", "WITH cte AS (SELECT 1) SELECT * FROM cte", true},
		{"TABLE command", "TABLE users", true},
		{"uppercase SELECT", "SELECT 1", true},
		{"mixed case", "SeLeCt * FROM t", true},

		// Leading SET followed by DML (Datadog trim_leading_set_stmts)
		{"SET then SELECT", "SET search_path = public; SELECT * FROM t", true},
		{"multiple SETs then SELECT", "SET a = 1; SET b = 2; SELECT 1", true},
		{"SET with comment then SELECT", "/* comment */ SET x = 1; SELECT 1", true},

		// Non-explainable utility commands
		{"SHOW command", "SHOW server_version", false},
		{"SET without DML", "SET search_path = public", false},
		{"VACUUM", "VACUUM ANALYZE users", false},
		{"ANALYZE", "ANALYZE users", false},
		{"CREATE TABLE", "CREATE TABLE t (id int)", false},
		{"ALTER TABLE", "ALTER TABLE t ADD COLUMN name text", false},
		{"DROP TABLE", "DROP TABLE t", false},
		{"GRANT", "GRANT SELECT ON t TO user1", false},
		{"REVOKE", "REVOKE SELECT ON t FROM user1", false},
		{"COPY", "COPY t FROM stdin", false},
		{"RESET", "RESET ALL", false},
		{"BEGIN", "BEGIN", false},
		{"COMMIT", "COMMIT", false},
		{"ROLLBACK", "ROLLBACK", false},
		{"DEALLOCATE", "DEALLOCATE ALL", false},

		// Collector's own queries (recursive EXPLAIN prevention)
		{"EXPLAIN command", "EXPLAIN (FORMAT JSON) SELECT 1", false},
		{"our own collector query", "/* otel-collector-ignore */ SELECT 1", false},
		{"EXPLAIN EXECUTE", "EXPLAIN(FORMAT JSON) EXECUTE otel_12345(null)", false},

		// Edge cases
		{"empty string", "", false},
		{"whitespace only", "   ", false},
		{"parenthesized WITH", "(WITH cte AS (SELECT 1) SELECT * FROM cte)", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := canExplainQuery(tc.query)
			assert.Equal(t, tc.expected, result, "canExplainQuery(%q) = %v, want %v", tc.query, result, tc.expected)
		})
	}
}

func TestExplainQuery(t *testing.T) {
	testCases := []struct {
		name           string
		query          string
		queryID        string
		paramCount     int  // for parameterized: number of params (from pg_prepared_statements)
		nonParam       bool // true = no $N, use direct EXPLAIN
		mockPlanResult string
	}{
		{
			name:           "query with no parameters",
			query:          "SELECT * FROM users",
			queryID:        "12345",
			nonParam:       true,
			mockPlanResult: `[{"Plan":{"Node Type":"Seq Scan","Relation Name":"users"}}]`,
		},
		{
			name:           "query with single parameter",
			query:          "SELECT * FROM users WHERE id = $1",
			queryID:        "12346",
			paramCount:     1,
			mockPlanResult: `[{"Plan":{"Node Type":"Index Scan","Relation Name":"users"}}]`,
		},
		{
			name:           "query with multiple parameters",
			query:          "SELECT * FROM orders WHERE user_id = $1 AND status = $2 AND created_at > $3",
			queryID:        "12347",
			paramCount:     3,
			mockPlanResult: `[{"Plan":{"Node Type":"Index Scan","Relation Name":"orders"}}]`,
		},
		{
			name:           "query with hyphenated queryID",
			query:          "SELECT * FROM products WHERE id = $1",
			queryID:        "abc-def-123",
			paramCount:     1,
			mockPlanResult: `[{"Plan":{"Node Type":"Index Scan","Relation Name":"products"}}]`,
		},
	}

	// Non-explainable queries should return empty plan without error
	t.Run("SHOW command returns empty plan without error", func(t *testing.T) {
		db, _, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer db.Close()
		logger, err := zap.NewProduction()
		require.NoError(t, err)
		client := &postgreSQLClient{client: WrapDBWithIgnore(db), closeFn: func() error { return nil }}
		plan, err := client.explainQuery("SHOW server_version", "show-1", logger)
		require.NoError(t, err)
		assert.Empty(t, plan)
	})

	t.Run("EXPLAIN query returns empty plan without error", func(t *testing.T) {
		db, _, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer db.Close()
		logger, err := zap.NewProduction()
		require.NoError(t, err)
		client := &postgreSQLClient{client: WrapDBWithIgnore(db), closeFn: func() error { return nil }}
		plan, err := client.explainQuery("EXPLAIN (FORMAT JSON) SELECT 1", "explain-1", logger)
		require.NoError(t, err)
		assert.Empty(t, plan)
	})

	t.Run("VACUUM returns empty plan without error", func(t *testing.T) {
		db, _, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer db.Close()
		logger, err := zap.NewProduction()
		require.NoError(t, err)
		client := &postgreSQLClient{client: WrapDBWithIgnore(db), closeFn: func() error { return nil }}
		plan, err := client.explainQuery("VACUUM ANALYZE users", "vacuum-1", logger)
		require.NoError(t, err)
		assert.Empty(t, plan)
	})

	// Test parameterized query on PG < 12 separately (expects error)
	t.Run("parameterized query on PG11 returns error", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer db.Close()
		logger, err := zap.NewProduction()
		require.NoError(t, err)
		client := &postgreSQLClient{client: WrapDBWithIgnore(db), closeFn: func() error { return nil }}
		mock.ExpectQuery("/* otel-collector-ignore */ SHOW server_version;").WillReturnRows(
			sqlmock.NewRows([]string{"server_version"}).AddRow("11.0"),
		)
		plan, err := client.explainQuery("SELECT * FROM t WHERE id = $1", "999", logger)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parameterized query explain not supported")
		assert.Empty(t, plan)
	})

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer db.Close()

			logger, err := zap.NewProduction()
			require.NoError(t, err)

			client := &postgreSQLClient{
				client:  WrapDBWithIgnore(db),
				closeFn: func() error { return nil },
			}

			if tc.nonParam {
				// Non-parameterized: single EXPLAIN (FORMAT JSON) <query>
				mock.ExpectQuery("/* otel-collector-ignore */ EXPLAIN (FORMAT JSON) " + tc.query).WillReturnRows(
					sqlmock.NewRows([]string{"QUERY PLAN"}).AddRow(tc.mockPlanResult),
				)
			} else {
				// Parameterized (Datadog way): version, SET, PREPARE, pg_prepared_statements, EXPLAIN EXECUTE, DEALLOCATE
				prepName := "otel_" + strings.ReplaceAll(tc.queryID, "-", "_")
				mock.ExpectQuery("/* otel-collector-ignore */ SHOW server_version;").WillReturnRows(
					sqlmock.NewRows([]string{"server_version"}).AddRow("14.0"),
				)
				mock.ExpectExec("/* otel-collector-ignore */ SET plan_cache_mode = force_generic_plan").WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectExec("/* otel-collector-ignore */ PREPARE " + prepName + " AS " + tc.query).WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectQuery("SELECT COALESCE(array_length(parameter_types, 1), 0) FROM pg_prepared_statements WHERE name = $1").
					WithArgs(prepName).
					WillReturnRows(sqlmock.NewRows([]string{"coalesce"}).AddRow(tc.paramCount))
				nulls := make([]string, tc.paramCount)
				for i := range nulls {
					nulls[i] = "null"
				}
				explainSQL := "/* otel-collector-ignore */ EXPLAIN (FORMAT JSON) EXECUTE " + prepName + "(" + strings.Join(nulls, ", ") + ")"
				mock.ExpectQuery(explainSQL).WillReturnRows(
					sqlmock.NewRows([]string{"QUERY PLAN"}).AddRow(tc.mockPlanResult),
				)
				mock.ExpectExec("/* otel-collector-ignore */ DEALLOCATE PREPARE " + prepName).WillReturnResult(sqlmock.NewResult(0, 0))
			}

			plan, err := client.explainQuery(tc.query, tc.queryID, logger)
			require.NoError(t, err)
			assert.Equal(t, tc.mockPlanResult, plan)
		})
	}
}

type (
	mockClientFactory struct{ mock.Mock }
	mockClient        struct {
		mock.Mock
		// discoverable is what listDatabases returns for this mock, used to
		// render an unrestricted selection back to the name list the
		// expectations are written against.
		discoverable []string
	}
	mockSimpleClientFactory struct {
		db *sql.DB
	}
)

// explainQuery implements client.
func (*mockClient) explainQuery(string, string, *zap.Logger) (string, error) {
	panic("unimplemented")
}

// getTopQuery implements client.
func (*mockClient) getTopQuery(context.Context, int64, databaseSelection, *zap.Logger) ([]topQueryStatRow, error) {
	panic("unimplemented")
}

// The replication facts need a server in recovery; the shared mock is a plain
// primary, so these are covered by TestReplicationFacts.
func (*mockClient) getReplicaState(context.Context) (*replicaState, error) { return nil, nil }

func (*mockClient) getReplicationSlots(context.Context) ([]replicationSlot, error) {
	return nil, nil
}

func (*mockClient) getTransactionIDAges(context.Context) (map[databaseName]int64, error) {
	return nil, nil
}

func (*mockClient) getWALStats(context.Context) (int64, int64, error) {
	return 10, 1024, nil
}

func (*mockClient) getTransactionsStats(context.Context) (float64, float64, error) {
	return 100.0, 500.0, nil
}

func (*mockClient) getConnectionStats(context.Context, databaseSelection) (map[databaseName][]connectionStat, error) {
	return map[databaseName][]connectionStat{
		"otel": {
			{database: "otel", user: "otel", app: "otel", state: "active", count: 1},
		},
	}, nil
}

// close implements postgreSQLClientFactory.
func (mockSimpleClientFactory) close() error {
	return nil
}

// getClient implements postgreSQLClientFactory.
func (m mockSimpleClientFactory) getClient(string) (client, error) {
	return &postgreSQLClient{
		client:  WrapDBWithIgnore(m.db),
		closeFn: m.close,
	}, nil
}

// getQuerySamples implements client.
func (*mockClient) getQuerySamples(context.Context, int64, float64, databaseSelection, *zap.Logger) ([]map[string]any, float64, error) {
	panic("this should not be invoked")
}

var _ client = &mockClient{}

func (m *mockClient) Close() error {
	args := m.Called()
	return args.Error(0)
}

func (m *mockClient) getDatabaseStats(_ context.Context, sel databaseSelection) (map[databaseName]databaseStats, error) {
	// Expectations are registered against the database name list these tests
	// were written with. A restricted selection carries that list; an
	// unrestricted one is satisfied by whatever discovery returned, which for
	// these mocks is the same list, so it is substituted here.
	args := m.Called(m.selectionNames(sel))
	return args.Get(0).(map[databaseName]databaseStats), args.Error(1)
}

func (m *mockClient) getDatabaseLocks(ctx context.Context) ([]databaseLocks, error) {
	args := m.Called(ctx)
	return args.Get(0).([]databaseLocks), args.Error(1)
}

func (m *mockClient) getBackends(_ context.Context, sel databaseSelection) (map[databaseName]int64, error) {
	// Expectations are registered against the database name list these tests
	// were written with. A restricted selection carries that list; an
	// unrestricted one is satisfied by whatever discovery returned, which for
	// these mocks is the same list, so it is substituted here.
	args := m.Called(m.selectionNames(sel))
	return args.Get(0).(map[databaseName]int64), args.Error(1)
}

func (m *mockClient) getDatabaseSize(_ context.Context, sel databaseSelection) (map[databaseName]int64, error) {
	// Expectations are registered against the database name list these tests
	// were written with. A restricted selection carries that list; an
	// unrestricted one is satisfied by whatever discovery returned, which for
	// these mocks is the same list, so it is substituted here.
	args := m.Called(m.selectionNames(sel))
	return args.Get(0).(map[databaseName]int64), args.Error(1)
}

func (m *mockClient) getDatabaseTableMetrics(ctx context.Context, database string) (map[tableIdentifier]tableStats, error) {
	args := m.Called(ctx, database)
	return args.Get(0).(map[tableIdentifier]tableStats), args.Error(1)
}

func (m *mockClient) getBlocksReadByTable(ctx context.Context, database string) (map[tableIdentifier]tableIOStats, error) {
	args := m.Called(ctx, database)
	return args.Get(0).(map[tableIdentifier]tableIOStats), args.Error(1)
}

func (m *mockClient) getIndexStats(ctx context.Context, database string) (map[indexIdentifer]indexStat, error) {
	args := m.Called(ctx, database)
	return args.Get(0).(map[indexIdentifer]indexStat), args.Error(1)
}

func (m *mockClient) getFunctionStats(ctx context.Context, database string) (map[functionIdentifer]functionStat, error) {
	args := m.Called(ctx, database)
	return args.Get(0).(map[functionIdentifer]functionStat), args.Error(1)
}

func (m *mockClient) getQueryStats(ctx context.Context, sel databaseSelection) ([]queryStats, error) {
	args := m.Called(ctx)
	return args.Get(0).([]queryStats), args.Error(1)
}

func (*mockClient) getQueryStatsMax(context.Context) (int, error) {
	return defaultQueryTextCacheSize, nil
}

func (m *mockClient) getQueryTexts(ctx context.Context, keys []queryStatsKey) (map[queryStatsKey]string, error) {
	args := m.Called(ctx, keys)
	return args.Get(0).(map[queryStatsKey]string), args.Error(1)
}

func (m *mockClient) getBufferHit(ctx context.Context, sel databaseSelection) ([]BufferHit, error) {
	args := m.Called(ctx)
	hits := args.Get(0).([]BufferHit)
	// Honour the selection like the other collectors' mocks do. Returning a
	// fixed list regardless of scope left the scoped golden files unable to
	// falsify anything for this metric: they matched whether or not filtering
	// worked.
	//
	// This mirrors datnamePredicate rather than inventing its own rule, because
	// the golden files record what the real SQL would return. An empty dbName
	// stands for a NULL datname -- pg_stat_database carries a row for shared
	// objects that belong to no database -- and NULL survives an exclusion
	// predicate while an allowlist drops it.
	filtered := make([]BufferHit, 0, len(hits))
	for _, hit := range hits {
		if hit.dbName == "" {
			if !sel.isRestricted() {
				filtered = append(filtered, hit)
			}
			continue
		}
		if sel.includes(hit.dbName) {
			filtered = append(filtered, hit)
		}
	}
	return filtered, args.Error(1)
}

func (m *mockClient) getRowStats(ctx context.Context) ([]RowStats, error) {
	args := m.Called(ctx)
	return args.Get(0).([]RowStats), args.Error(1)
}

func (m *mockClient) getVersionString(ctx context.Context) (string, error) {
	args := m.Called(ctx)
	return args.Get(0).(string), args.Error(1)
}

func (m *mockClient) getTableBloatStats(ctx context.Context, db string) (map[tableIdentifier]tableBloatStats, error) {
	args := m.Called(ctx, db)
	return args.Get(0).(map[tableIdentifier]tableBloatStats), args.Error(1)
}

func (m *mockClient) getIndexBloatStats(ctx context.Context, db string) (map[indexIdentifer]indexBloatStats, error) {
	args := m.Called(ctx, db)
	return args.Get(0).(map[indexIdentifer]indexBloatStats), args.Error(1)
}

func (m *mockClient) getBGWriterStats(ctx context.Context) (*bgStat, error) {
	args := m.Called(ctx)
	return args.Get(0).(*bgStat), args.Error(1)
}

func (m *mockClient) getMaxConnections(ctx context.Context) (int64, error) {
	args := m.Called(ctx)
	return args.Get(0).(int64), args.Error(1)
}

func (m *mockClient) getActiveConnections(ctx context.Context) (int64, error) {
	args := m.Called(ctx)
	return args.Get(0).(int64), args.Error(1)
}

func (m *mockClient) getLatestWalAgeSeconds(ctx context.Context) (int64, error) {
	args := m.Called(ctx)
	return args.Get(0).(int64), args.Error(1)
}

func (m *mockClient) getReplicationStats(ctx context.Context) ([]replicationStats, error) {
	args := m.Called(ctx)
	return args.Get(0).([]replicationStats), args.Error(1)
}

func (m *mockClient) listDatabases(_ context.Context) ([]string, error) {
	args := m.Called()
	return args.Get(0).([]string), args.Error(1)
}

func (m *mockClient) getVersion(_ context.Context) (string, error) {
	args := m.Called()
	return args.String(0), args.Error(1)
}

func (m *mockClientFactory) getClient(database string) (client, error) {
	args := m.Called(database)
	return args.Get(0).(client), args.Error(1)
}

func (m *mockClientFactory) close() error {
	args := m.Called()
	return args.Error(0)
}

func (m *mockClientFactory) initMocks(databases []string) {
	listClient := new(mockClient)
	listClient.initMocks(defaultPostgreSQLDatabase, "public", databases, 0)
	m.On("getClient", defaultPostgreSQLDatabase).Return(listClient, nil)

	for index, db := range databases {
		client := new(mockClient)
		client.initMocks(db, "public", databases, index)
		m.On("getClient", db).Return(client, nil)
	}
}

// selectionNames renders a selection back to the database-name list the
// expectations in these tests are written against.
func (m *mockClient) selectionNames(sel databaseSelection) []string {
	if sel.isRestricted() {
		return sel.effectiveDatabases(nil)
	}
	return sel.apply(m.discoverable)
}

func (m *mockClient) initMocks(database, schema string, databases []string, index int) {
	m.discoverable = databases
	m.On("Close").Return(nil)

	if database == defaultPostgreSQLDatabase {
		m.On("listDatabases").Return(databases, nil)

		dbStats := map[databaseName]databaseStats{}
		dbSize := map[databaseName]int64{}
		backends := map[databaseName]int64{}

		for idx, db := range databases {
			dbStats[databaseName(db)] = databaseStats{
				transactionCommitted: int64(idx + 1),
				transactionRollback:  int64(idx + 2),
				deadlocks:            int64(idx + 3),
				tempFiles:            int64(idx + 4),
				tupUpdated:           int64(idx + 5),
				tupReturned:          int64(idx + 6),
				tupFetched:           int64(idx + 7),
				tupInserted:          int64(idx + 8),
				tupDeleted:           int64(idx + 9),
				blksHit:              int64(idx + 10),
				blksRead:             int64(idx + 11),
				tempIo:               int64(idx + 12),
			}
			dbSize[databaseName(db)] = int64(idx + 4)
			backends[databaseName(db)] = int64(idx + 3)
		}

		m.On("getDatabaseStats", databases).Return(dbStats, nil)
		m.On("getDatabaseSize", databases).Return(dbSize, nil)
		m.On("getBackends", databases).Return(backends, nil)
		m.On("getBGWriterStats", mock.Anything).Return(&bgStat{
			checkpointsReq:       1,
			checkpointsScheduled: 2,
			checkpointWriteTime:  3.12,
			checkpointSyncTime:   4.23,
			bgWrites:             5,
			bufferBackendWrites:  7,
			bufferFsyncWrites:    8,
			bufferCheckpoints:    9,
			buffersAllocated:     10,
			maxWritten:           11,
		}, nil)
		m.On("getMaxConnections", mock.Anything).Return(int64(100), nil)
		m.On("getActiveConnections", mock.Anything).Return(int64(1), nil)
		m.On("getVersionString", mock.Anything).Return("16.3 (Ubuntu 16.3-1.pgdg22.04+1)", nil)
		m.On("getLatestWalAgeSeconds", mock.Anything).Return(int64(3600), nil)
		m.On("getDatabaseLocks", mock.Anything).Return([]databaseLocks{
			{
				relation: "pg_locks",
				mode:     "AccessShareLock",
				lockType: "relation",
				locks:    3600,
			},
			{
				relation: "pg_class",
				mode:     "AccessShareLock",
				lockType: "relation",
				locks:    5600,
			},
		}, nil)
		m.On("getDatabaseLocks", mock.Anything).Return([]databaseLocks{
			{
				relation: "abd_table",
				mode:     "ExplicitLock",
				lockType: "relation",
				locks:    1600,
			},
			{
				relation: "pg_class",
				mode:     "AccessShareLock",
				lockType: "relation",
				locks:    5600,
			},
		}, errors.New("some error"))
		m.On("getReplicationStats", mock.Anything).Return([]replicationStats{
			{
				clientAddr:   "unix",
				pendingBytes: 1024,
				flushLagInt:  600,
				replayLagInt: 700,
				writeLagInt:  800,
				flushLag:     600.400,
				replayLag:    700.550,
				writeLag:     800.660,
			},
			{
				clientAddr:   "nulls",
				pendingBytes: -1,
				flushLagInt:  -1,
				replayLagInt: -1,
				writeLagInt:  -1,
				flushLag:     -1,
				replayLag:    -1,
				writeLag:     -1,
			},
		}, nil)
		m.On("getQueryStats", mock.Anything).Return([]queryStats{
			{
				queryID:       "6366587321661213570",
				queryText:     "SELECT department, COUNT(*) AS num_employees FROM employees GROUP BY department",
				queryCount:    1,
				queryExecTime: 16401,
			},
			{
				queryID:       "7034792503091443675",
				queryText:     "SELECT datname, count(*) as count from pg_stat_activity WHERE datname IN ($1) GROUP BY datname",
				queryCount:    5,
				queryExecTime: 416529,
			},
			{
				queryID:       "-5872536860935463852",
				queryText:     "SELECT MIN(salary) AS lowest_salary_in_highest_paying_dept FROM employees WHERE department = (SELECT department FROM employees GROUP BY department ORDER BY AVG(salary) DESC LIMIT $1)",
				queryCount:    1,
				queryExecTime: 25141,
			},
		}, nil)

		m.On("getBufferHit", mock.Anything).Return([]BufferHit{
			{
				dbName: "",
				hits:   2148,
			},
			{
				dbName: "postgres",
				hits:   9053,
			},
			{
				dbName: "template1",
				hits:   8527,
			},
			{
				dbName: "template0",
				hits:   0,
			},
		}, nil)
		m.On("getRowStats", mock.Anything).Return([]RowStats{
			{
				relationName:   "public.table1",
				rowsReturned:   41923,
				rowsFetched:    0,   //
				rowsInserted:   165, //
				rowsUpdated:    2,   //
				rowsDeleted:    88,  //
				rowsHotUpdated: 2,
				liveRows:       77, //
				deadRows:       90,
			},
			// {
			// 	relationName:   "public.table2",
			// 	rowsReturned:   41923,
			// 	rowsFetched:    0,
			// 	rowsInserted:   165,
			// 	rowsUpdated:    2,
			// 	rowsDeleted:    88,
			// 	rowsHotUpdated: 2,
			// 	liveRows:       77,
			// 	deadRows:       90,
			// },
		}, nil)
	} else {
		table1 := "table1"
		table2 := "table2"
		tableMetrics := map[tableIdentifier]tableStats{
			tableKey(database, schema, table1): {
				database:         database,
				schema:           schema,
				table:            table1,
				live:             int64(index + 7),
				dead:             int64(index + 8),
				inserts:          int64(index + 39),
				upd:              int64(index + 40),
				del:              int64(index + 41),
				hotUpd:           int64(index + 42),
				size:             int64(index + 43),
				vacuumCount:      int64(index + 44),
				autovacuumCount:  int64(index + 52),
				analyzeCount:     int64(index + 53),
				autoanalyzeCount: int64(index + 54),
				seqScans:         int64(index + 45),
			},
			tableKey(database, schema, table2): {
				database:         database,
				schema:           schema,
				table:            table2,
				live:             int64(index + 9),
				dead:             int64(index + 10),
				inserts:          int64(index + 43),
				upd:              int64(index + 44),
				del:              int64(index + 45),
				hotUpd:           int64(index + 46),
				size:             int64(index + 47),
				vacuumCount:      int64(index + 48),
				autovacuumCount:  int64(index + 55),
				analyzeCount:     int64(index + 56),
				autoanalyzeCount: int64(index + 57),
				seqScans:         int64(index + 49),
			},
		}

		blocksMetrics := map[tableIdentifier]tableIOStats{
			tableKey(database, schema, table1): {
				database:  database,
				schema:    schema,
				table:     table1,
				heapRead:  int64(index + 19),
				heapHit:   int64(index + 20),
				idxRead:   int64(index + 21),
				idxHit:    int64(index + 22),
				toastRead: int64(index + 23),
				toastHit:  int64(index + 24),
				tidxRead:  int64(index + 25),
				tidxHit:   int64(index + 26),
			},
			tableKey(database, schema, table2): {
				database:  database,
				schema:    schema,
				table:     table2,
				heapRead:  int64(index + 27),
				heapHit:   int64(index + 28),
				idxRead:   int64(index + 29),
				idxHit:    int64(index + 30),
				toastRead: int64(index + 31),
				toastHit:  int64(index + 32),
				tidxRead:  int64(index + 33),
				tidxHit:   int64(index + 34),
			},
		}

		m.On("getDatabaseTableMetrics", mock.Anything, database).Return(tableMetrics, nil)
		m.On("getBlocksReadByTable", mock.Anything, database).Return(blocksMetrics, nil)

		tableBloatMetrics := map[tableIdentifier]tableBloatStats{
			tableKey(database, schema, table1): {
				database: database,
				schema:   schema,
				table:    table1,
				bloat:    float64(index + 58),
			},
			tableKey(database, schema, table2): {
				database: database,
				schema:   schema,
				table:    table2,
				bloat:    float64(index + 59),
			},
		}
		m.On("getTableBloatStats", mock.Anything, database).Return(tableBloatMetrics, nil)

		index1 := database + "_test1_pkey"
		index2 := database + "_test2_pkey"
		indexStats := map[indexIdentifer]indexStat{
			indexKey(database, schema, table1, index1): {
				database:   database,
				schema:     schema,
				table:      table1,
				index:      index1,
				scans:      int64(index + 35),
				size:       int64(index + 36),
				tuplesRead: int64(index + 39),
				blocksRead: int64(index + 40),
				blocksHit:  int64(index + 41),
			},
			indexKey(index2, schema, table2, index2): {
				database:   database,
				schema:     schema,
				table:      table2,
				index:      index2,
				scans:      int64(index + 37),
				size:       int64(index + 38),
				tuplesRead: int64(index + 42),
				blocksRead: int64(index + 43),
				blocksHit:  int64(index + 44),
			},
		}
		m.On("getIndexStats", mock.Anything, database).Return(indexStats, nil)

		indexBloatMetrics := map[indexIdentifer]indexBloatStats{
			indexKey(database, schema, table1, index1): {
				database:  database,
				schema:    schema,
				table:     table1,
				indexName: index1,
				bloat:     float64(index + 60),
			},
			indexKey(database, schema, table2, index2): {
				database:  database,
				schema:    schema,
				table:     table2,
				indexName: index2,
				bloat:     float64(index + 61),
			},
		}
		m.On("getIndexBloatStats", mock.Anything, database).Return(indexBloatMetrics, nil)

		function1 := "test_function1"
		function2 := "test_function2"
		functionStats := map[functionIdentifer]functionStat{
			functionKey(database, schema, function1): {
				database: database,
				schema:   schema,
				function: function1,
				calls:    int64(index + 50),
			},
			functionKey(database, schema, function2): {
				database: database,
				schema:   schema,
				function: function2,
				calls:    int64(index + 51),
			},
		}
		m.On("getFunctionStats", mock.Anything, database).Return(functionStats, nil)
	}
}

func TestGetInstanceId(t *testing.T) {
	localhostName, _ := os.Hostname()

	instanceString := "example.com:5432"
	instanceID := getInstanceID(instanceString, zap.NewNop())
	assert.Equal(t, "example.com:5432", instanceID)

	localHostStringUppercase := "Localhost:5432"
	localInstanceID := getInstanceID(localHostStringUppercase, zap.NewNop())
	assert.NotNil(t, localInstanceID)
	assert.Equal(t, localhostName+":5432", localInstanceID)

	localHostString := "127.0.0.1:5432"
	localInstanceID = getInstanceID(localHostString, zap.NewNop())
	assert.NotNil(t, localInstanceID)
	assert.Equal(t, localhostName+":5432", localInstanceID)

	localHostStringIPV6 := "[::1]:5432"
	localInstanceID = getInstanceID(localHostStringIPV6, zap.NewNop())
	assert.NotNil(t, localInstanceID)
	assert.Equal(t, localhostName+":5432", localInstanceID)

	hostNameErrorSample := ""
	localInstanceID = getInstanceID(hostNameErrorSample, zap.NewNop())
	assert.NotNil(t, localInstanceID)
	assert.Equal(t, "unknown:5432", localInstanceID)
}

func TestParseBlockingPids(t *testing.T) {
	logger := zap.NewNop()

	tests := []struct {
		name  string
		input string
		want  []any
	}{
		{name: "empty string", input: "", want: []any{}},
		{name: "empty array literal", input: "{}", want: []any{}},
		{name: "single pid", input: "{12345}", want: []any{int64(12345)}},
		{name: "multiple sorted", input: "{12345,67890}", want: []any{int64(12345), int64(67890)}},
		{name: "multiple unsorted is sorted ascending", input: "{67890,12345}", want: []any{int64(12345), int64(67890)}},
		{name: "spaces tolerated", input: "{ 67890 , 12345 }", want: []any{int64(12345), int64(67890)}},
		{name: "malformed surroundings yields empty", input: "12345,67890", want: []any{}},
		{name: "malformed element skipped", input: "{12345,not_a_number,67890}", want: []any{int64(12345), int64(67890)}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseBlockingPids(tt.input, logger)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestBlockingPidsToKey(t *testing.T) {
	tests := []struct {
		name string
		in   []any
		want string
	}{
		{name: "nil", in: nil, want: ""},
		{name: "empty", in: []any{}, want: ""},
		{name: "single", in: []any{int64(42)}, want: "42"},
		{name: "two", in: []any{int64(1), int64(2)}, want: "1,2"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, blockingPidsToKey(tt.in))
		})
	}
}

// TestQuerySampleDedupKeyIncludesBlockingPids exercises the hybrid dedup behaviour:
// a row with the same (pid, query_start) but a different blocking_pids set must
// re-emit, while an identical re-sighting must be skipped unless the session is
// blocked or idle in a transaction.
func TestQuerySampleDedupKeyIncludesBlockingPids(t *testing.T) {
	cfg := createDefaultConfig().(*Config)
	cfg.Databases = []string{}
	cfg.Events.DbServerQuerySample.Enabled = true

	settings := receivertest.NewNopSettings(metadata.Type)
	settings.TelemetrySettings = component.TelemetrySettings{Logger: zap.NewNop()}

	scraper := newPostgreSQLScraper(settings, cfg, mockSimpleClientFactory{}, newStatementStateCache(1), newTTLCache[queryPlanKey, string](1, time.Second))

	baseRow := func() map[string]any {
		return map[string]any{
			dbAttributePrefix + querySampleColumnState:           "active",
			dbAttributePrefix + querySampleColumnPID:             int64(1450),
			dbAttributePrefix + querySampleColumnQueryStart:      "2025-02-12T16:37:54.843+08:00",
			dbAttributePrefix + querySampleColumnApplicationName: "receiver",
			dbAttributePrefix + querySampleColumnClientHostname:  "otel",
			dbAttributePrefix + querySampleColumnBackendType:     "client backend",
			dbAttributePrefix + querySampleColumnXactStart:       "",
			dbAttributePrefix + querySampleColumnStateChange:     "",
			dbAttributePrefix + querySampleColumnWaitEvent:       "",
			dbAttributePrefix + querySampleColumnWaitEventType:   "",
			dbAttributePrefix + querySampleColumnBackendXid:      int64(0),
			dbAttributePrefix + querySampleColumnQueryID:         "qid",
			postgresqlTotalExecTimeAttributeName:                 float64(1.2),
			"event.type":                                         "query_sample",
			"db.query.comment":                                   "",
			"db.query.tables":                                    "pg_stat_activity",
			"db.namespace":                                       "postgres",
			"user.name":                                          "otelu",
			"db.query.text":                                      "select 1",
			"network.peer.address":                               "11.4.5.14",
			"network.peer.port":                                  int64(114514),
		}
	}

	withBlocking := func(pids []any) map[string]any {
		row := baseRow()
		row[dbAttributePrefix+querySampleColumnBlockingPids] = pids
		return row
	}

	// Each step represents one scrape and produces zero or more events.
	// Capture how many events were emitted by counting log records before and after.
	scrape := func(rows []map[string]any) int {
		client := &fakeQuerySamplesClient{rows: rows}
		before := scraper.lb.Emit().LogRecordCount()
		scraper.collectQuerySamples(t.Context(), client, 30, &errsMux{}, zap.NewNop())
		after := scraper.lb.Emit().LogRecordCount()
		// The Emit() above drains the buffer, so the diff equals what this scrape produced.
		_ = before
		return after
	}

	// 1. blocking=[] -> emit
	require.Equal(t, 1, scrape([]map[string]any{withBlocking([]any{})}))
	// 2. blocking=[100] -> emit (key changed)
	require.Equal(t, 1, scrape([]map[string]any{withBlocking([]any{int64(100)})}))
	// 3. blocking=[100] again -> emit (it still waits)
	require.Equal(t, 1, scrape([]map[string]any{withBlocking([]any{int64(100)})}))
	// 4. blocking=[] again -> emit (key changed back)
	require.Equal(t, 1, scrape([]map[string]any{withBlocking([]any{})}))
	// 5. blocking=[] again -> skip
	require.Equal(t, 0, scrape([]map[string]any{withBlocking([]any{})}))

	// A transaction that stays open without a running statement is reported at every scrape.
	idleInTransaction := baseRow()
	idleInTransaction[dbAttributePrefix+querySampleColumnState] = "idle in transaction"
	require.Equal(t, 1, scrape([]map[string]any{idleInTransaction}))
	require.Equal(t, 1, scrape([]map[string]any{idleInTransaction}))
}

// fakeQuerySamplesClient implements just enough of the client interface for the
// dedup-key transition test above; only getQuerySamples is exercised.
type fakeQuerySamplesClient struct {
	client
	rows []map[string]any
}

func (f *fakeQuerySamplesClient) getQuerySamples(_ context.Context, _ int64, newest float64, _ databaseSelection, _ *zap.Logger) ([]map[string]any, float64, error) {
	return f.rows, newest, nil
}

// recordingClientFactory notes every database a caller asked for a connection
// to, so a test can assert on connections that were never opened.
type recordingClientFactory struct {
	db        *sql.DB
	requested []string
}

func (f *recordingClientFactory) getClient(database string) (client, error) {
	f.requested = append(f.requested, database)
	return &postgreSQLClient{
		client:  WrapDBWithIgnore(f.db),
		closeFn: func() error { return nil },
	}, nil
}

func (*recordingClientFactory) close() error { return nil }

// TestScrapeTopQuerySkipsExplainOutsideSelection pins the membership check that
// guards EXPLAIN.
//
// EXPLAIN is the one place this receiver connects to a database named by the
// data rather than by its own configuration, so the row's datname decides where
// a connection opens. The SQL predicate already restricts which rows come back,
// which is exactly why the second check is easy to delete as redundant: nothing
// else fails if it goes. It is defence in depth for a row that arrives out of
// scope anyway -- a dbid that resolved to a database the operator did not
// select -- and an unselected database must never see a connection.
func TestScrapeTopQuerySkipsExplainOutsideSelection(t *testing.T) {
	cfg := createDefaultConfig().(*Config)
	// The row below reports datname "unselected". The selection names only
	// "otherdb", so that row is out of scope.
	//
	// The row's database must also not be `postgres`: that one is connected to
	// regardless of the selection, as the control connection that reads the
	// server-wide view, so a row naming it could not distinguish the EXPLAIN
	// connection from the listing connection.
	cfg.Databases = []string{"otherdb"}
	cfg.Events.DbServerTopQuery.Enabled = true

	// Regexp matching: a restricted selection renders a dbid predicate into the
	// top-query SQL, so the unrestricted fixture the other tests embed does not
	// apply here. The rendered text is not what this test is about.
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	factory := &recordingClientFactory{db: db}

	settings := receivertest.NewNopSettings(metadata.Type)
	settings.TelemetrySettings = component.TelemetrySettings{Logger: zap.NewNop()}

	scraper := newPostgreSQLScraper(settings, cfg, factory,
		newStatementStateCache(30), newTTLCache[queryPlanKey, string](1, time.Second))

	expectedValues := []driverValue{
		int64(123), "unselected", int64(1111), int64(1112), int64(1113), int64(1114),
		int64(1115), int64(1116), "select * from pg_stat_activity where id = 32",
		int64(114514), "master", int64(30), 11000.0, 12000.0, 100.0, 200.0,
		int64(16384), int64(10), true, nil,
	}

	// Seed the previous scrape's counters under this row's identity. Without a
	// baseline the row is a first observation, which is not reportable, and it
	// would never reach the EXPLAIN branch this test is about -- the test would
	// then pass with the guard deleted.
	scraper.statements.lru.Add(
		statementIdentity{queryID: 114514, dbID: 16384, userID: 10, topLevel: true},
		statementSnapshot{counters: statementCounters{
			calls: 120, rows: 20,
			sharedBlksDirtied: 1110, sharedBlksHit: 1110,
			sharedBlksRead: 1110, sharedBlksWritten: 1110,
			tempBlksRead: 1110, tempBlksWritten: 1110,
			totalExecTimeMS: 10000, totalPlanTimeMS: 11000,
		}})

	expectPgStatStatementsVersionRegexp(mock, "1.9")
	mock.ExpectQuery(`FROM\s+public\.pg_stat_statements`).
		WillReturnRows(sqlmock.NewRows(benchmarkTopQueryColumns).AddRow(expectedValues...))
	// No EXPLAIN is queued: issuing one fails ExpectationsWereMet below.

	_, err = scraper.scrapeTopQuery(t.Context(), 31, 32, 33)
	require.NoError(t, err)

	// The listing connection is expected; a connection to the row's own
	// database is the thing under test.
	assert.NotContains(t, factory.requested, "unselected",
		"EXPLAIN must not open a connection to a database outside the selection")
	require.NoError(t, mock.ExpectationsWereMet())
}
