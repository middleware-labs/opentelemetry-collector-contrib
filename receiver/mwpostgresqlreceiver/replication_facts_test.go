// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package postgresqlreceiver

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/receiver/receivertest"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/postgresqlreceiver/internal/metadata"
)

// factsClient serves fixed replication facts on top of the counting client.
type factsClient struct {
	*countingClient
	state    *replicaState
	slots    []replicationSlot
	ages     map[databaseName]int64
	stateErr error
}

func (f *factsClient) getReplicaState(context.Context) (*replicaState, error) {
	return f.state, f.stateErr
}

func (f *factsClient) getReplicationSlots(context.Context) ([]replicationSlot, error) {
	return f.slots, nil
}

func (f *factsClient) getTransactionIDAges(context.Context) (map[databaseName]int64, error) {
	return f.ages, nil
}

type factsFactory struct{ c client }

func (*factsFactory) close() error { return nil }

func (f *factsFactory) getClient(string) (client, error) { return f.c, nil }

type point struct {
	attrs map[string]any
	value float64
	db    string
}

func scrapeFacts(t *testing.T, c *factsClient, databases []string) map[string][]point {
	t.Helper()
	cfg := createDefaultConfig().(*Config)
	cfg.Databases = databases
	s := newPostgreSQLScraper(receivertest.NewNopSettings(metadata.Type), cfg, &factsFactory{c: c}, newStatementStateCache(1), newTTLCache[queryPlanKey, string](1, time.Second))
	m, err := s.scrape(t.Context())
	require.NoError(t, err)
	return collectPoints(m)
}

func collectPoints(m pmetric.Metrics) map[string][]point {
	out := map[string][]point{}
	for i := 0; i < m.ResourceMetrics().Len(); i++ {
		rm := m.ResourceMetrics().At(i)
		db := ""
		if v, ok := rm.Resource().Attributes().Get("postgresql.database.name"); ok {
			db = v.Str()
		}
		for j := 0; j < rm.ScopeMetrics().Len(); j++ {
			ms := rm.ScopeMetrics().At(j).Metrics()
			for k := 0; k < ms.Len(); k++ {
				metric := ms.At(k)
				if metric.Type() != pmetric.MetricTypeGauge {
					continue
				}
				dps := metric.Gauge().DataPoints()
				for d := 0; d < dps.Len(); d++ {
					dp := dps.At(d)
					v := dp.DoubleValue()
					if dp.ValueType() == pmetric.NumberDataPointValueTypeInt {
						v = float64(dp.IntValue())
					}
					out[metric.Name()] = append(out[metric.Name()], point{attrs: dp.Attributes().AsRaw(), value: v, db: db})
				}
			}
		}
	}
	return out
}

func TestReplicationFactsStandby(t *testing.T) {
	c := &factsClient{
		countingClient: newCountingClient(),
		state:          &replicaState{source: "orders-primary:5432", streaming: true, lagSeconds: 2.5, hasLag: true, plannedDelayS: 3600},
		slots: []replicationSlot{
			{name: "orders_slot", slotType: "physical", active: false, retainedBytes: 16 << 20},
			{name: "bad_type", slotType: "weird", retainedBytes: 1},
		},
		ages: map[databaseName]int64{"orders": 100, "template0": 200, "template1": 300, "postgres": 400},
	}
	got := scrapeFacts(t, c, []string{"orders"})

	src := map[string]any{"postgresql.replication.source": "orders-primary:5432"}
	assert.Equal(t, []point{{attrs: src, value: 2.5}}, got["postgresql.replica.lag"])
	assert.Equal(t, []point{{attrs: src, value: 1}}, got["postgresql.replica.streaming"])
	assert.Equal(t, []point{{attrs: map[string]any{}, value: 3600}}, got["postgresql.replica.delay.planned"])
	assert.Equal(t, []point{{attrs: map[string]any{
		"postgresql.replication.slot.name":   "orders_slot",
		"postgresql.replication.slot.type":   "physical",
		"postgresql.replication.slot.active": false,
	}, value: 16 << 20}}, got["postgresql.replication.slot.retained"])
	// Templates are always listed, a user database only when selected.
	assert.ElementsMatch(t, []point{
		{attrs: map[string]any{}, value: 100, db: "orders"},
		{attrs: map[string]any{}, value: 200, db: "template0"},
		{attrs: map[string]any{}, value: 300, db: "template1"},
	}, got["postgresql.transaction_id.age"])
}

func TestReplicationFactsPrimaryEmitsNoReplicaMetrics(t *testing.T) {
	c := &factsClient{countingClient: newCountingClient()}
	got := scrapeFacts(t, c, nil)
	for _, name := range []string{"postgresql.replica.lag", "postgresql.replica.streaming", "postgresql.replica.delay.planned"} {
		assert.Empty(t, got[name], name)
	}
}

func TestReplicationFactsStandbyWithoutPrimary(t *testing.T) {
	c := &factsClient{countingClient: newCountingClient(), state: &replicaState{source: "gone:5432", lagSeconds: 40, hasLag: true}}
	got := scrapeFacts(t, c, nil)
	assert.Equal(t, 0.0, got["postgresql.replica.streaming"][0].value)
	assert.Equal(t, 40.0, got["postgresql.replica.lag"][0].value)
}

func TestReplicationFactsQueryErrorIsPartial(t *testing.T) {
	c := &factsClient{countingClient: newCountingClient(), stateErr: errors.New("boom")}
	cfg := createDefaultConfig().(*Config)
	s := newPostgreSQLScraper(receivertest.NewNopSettings(metadata.Type), cfg, &factsFactory{c: c}, newStatementStateCache(1), newTTLCache[queryPlanKey, string](1, time.Second))
	_, err := s.scrape(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")
}

func TestPrimaryConninfoSource(t *testing.T) {
	for conninfo, want := range map[string]string{
		"": "",
		"user=repl password='a b' host=10.0.0.5 port=6432 application_name=x":                              "10.0.0.5:6432",
		"host=primary user=repl password=secret":                                                           "primary:5432",
		"password='it\\'s host=evil' host=real":                                                            "real:5432",
		"host=a,b port=1,2":                                                                                "a:1",
		"postgresql://repl:secret@db.example:5433/postgres":                                                "db.example:5433",
		"user=replicator password=x channel_binding=prefer host='orders-primary' port=5432 sslmode=prefer": "orders-primary:5432",
		"user=repl": "",
	} {
		assert.Equal(t, want, primaryConninfoSource(conninfo), conninfo)
	}
}

func TestReplicationFactsUnknownSourceIsLeftOut(t *testing.T) {
	c := &factsClient{countingClient: newCountingClient(), state: &replicaState{streaming: false, lagSeconds: 5, hasLag: true}}
	got := scrapeFacts(t, c, nil)
	assert.Equal(t, []point{{attrs: map[string]any{}, value: 5}}, got["postgresql.replica.lag"])
	assert.Equal(t, []point{{attrs: map[string]any{}, value: 0}}, got["postgresql.replica.streaming"])
}
