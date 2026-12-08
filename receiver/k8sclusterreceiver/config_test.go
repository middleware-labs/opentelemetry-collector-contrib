// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package k8sclusterreceiver

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/confmap/confmaptest"

	"github.com/open-telemetry/opentelemetry-collector-contrib/internal/k8sconfig"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/metadata"
)

func TestLoadConfig(t *testing.T) {
	t.Parallel()

	cm, err := confmaptest.LoadConf(filepath.Join("testdata", "config.yaml"))
	require.NoError(t, err)

	tests := []struct {
		id          component.ID
		expected    component.Config
		expectedErr error
	}{
		{
			id:       component.NewIDWithName(metadata.Type, ""),
			expected: createDefaultConfig(),
		},
		{
			id: component.NewIDWithName(metadata.Type, "all_settings"),
			expected: &Config{
				Distribution:               distributionKubernetes,
				CollectionInterval:         30 * time.Second,
				NodeConditionTypesToReport: []string{"Ready", "MemoryPressure"},
				AllocatableTypesToReport:   []string{"cpu", "memory"},
				MetadataExporters:          []string{"nop"},
				APIConfig: k8sconfig.APIConfig{
					AuthType: k8sconfig.AuthTypeServiceAccount,
				},
				MetadataCollectionInterval: 30 * time.Minute,
				MetricsBuilderConfig:       metadata.NewDefaultMetricsBuilderConfig(),
			},
		},
		{
			id: component.NewIDWithName(metadata.Type, "partial_settings"),
			expected: &Config{
				Distribution:               distributionOpenShift,
				CollectionInterval:         30 * time.Second,
				NodeConditionTypesToReport: []string{"Ready"},
				APIConfig: k8sconfig.APIConfig{
					AuthType: k8sconfig.AuthTypeServiceAccount,
				},
				MetadataCollectionInterval: 5 * time.Minute,
				MetricsBuilderConfig:       metadata.NewDefaultMetricsBuilderConfig(),
			},
		},
		{
			id: component.NewIDWithName(metadata.Type, "idle_objects"),
			expected: func() *Config {
				cfg := createDefaultConfig().(*Config)
				cfg.DisabledKinds = []string{"ClusterRole", "clusterrolebinding"}
				cfg.SkipIdleReplicaSets = true
				cfg.FinishedJobRetention = time.Hour
				cfg.FinishedPodRetention = 30 * time.Minute
				return cfg
			}(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.id.String(), func(t *testing.T) {
			factory := NewFactory()
			cfg := factory.CreateDefaultConfig()

			sub, err := cm.Sub(tt.id.String())
			require.NoError(t, err)
			require.NoError(t, sub.Unmarshal(cfg))

			assert.NoError(t, confmap.Validate(cfg))
			assert.Equal(t, tt.expected, cfg)
		})
	}
}

func TestInvalidConfig(t *testing.T) {
	// No APIConfig
	cfg := &Config{
		Distribution:       distributionKubernetes,
		CollectionInterval: 30 * time.Second,
	}
	err := confmap.Validate(cfg)
	assert.Error(t, err)
	assert.ErrorContains(t, err, "invalid authType for kubernetes: ")

	// Wrong distro
	cfg = &Config{
		APIConfig:          k8sconfig.APIConfig{AuthType: k8sconfig.AuthTypeNone},
		Distribution:       "wrong",
		CollectionInterval: 30 * time.Second,
	}
	expectedErr := "\"wrong\" is not a supported distribution. Must be one of: \"openshift\", \"kubernetes\""
	err = confmap.Validate(cfg)
	assert.Error(t, err)
	assert.ErrorContains(t, err, expectedErr)
}

func TestIdleObjectSettingsDefaultOff(t *testing.T) {
	cfg := createDefaultConfig().(*Config)

	assert.Empty(t, cfg.DisabledKinds)
	assert.False(t, cfg.SkipIdleReplicaSets)
	assert.Zero(t, cfg.FinishedJobRetention)
	assert.Zero(t, cfg.FinishedPodRetention)
}

func TestInvalidIdleObjectSettings(t *testing.T) {
	tests := []struct {
		name    string
		modify  func(cfg *Config)
		wantErr string
	}{
		{
			name:    "required kind",
			modify:  func(cfg *Config) { cfg.DisabledKinds = []string{"pod"} },
			wantErr: `disabled_kinds: "pod" cannot be disabled`,
		},
		{
			name:    "unknown kind",
			modify:  func(cfg *Config) { cfg.DisabledKinds = []string{"Secret"} },
			wantErr: `disabled_kinds: "Secret" is not a supported kind`,
		},
		{
			name:    "negative job retention",
			modify:  func(cfg *Config) { cfg.FinishedJobRetention = -time.Minute },
			wantErr: "finished_job_retention must not be negative",
		},
		{
			name:    "negative pod retention",
			modify:  func(cfg *Config) { cfg.FinishedPodRetention = -time.Minute },
			wantErr: "finished_pod_retention must not be negative",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := createDefaultConfig().(*Config)
			tt.modify(cfg)

			assert.ErrorContains(t, cfg.Validate(), tt.wantErr)
		})
	}
}
