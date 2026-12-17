// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package mwsnmptrapreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmptrapreceiver"

import (
	"context"
	"fmt"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/receiver"
)

// componentType is the name used in a collector configuration.
var componentType = component.MustNewType("mwsnmptrap")

// scopeName is the instrumentation scope of the log records and telemetry.
const scopeName = "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmptrapreceiver"

const stability = component.StabilityLevelAlpha

// NewFactory returns the receiver factory.
func NewFactory() receiver.Factory {
	return receiver.NewFactory(
		componentType,
		func() component.Config { return createDefaultConfig() },
		receiver.WithLogs(createLogsReceiver, stability),
	)
}

func createLogsReceiver(_ context.Context, set receiver.Settings, rawCfg component.Config, next consumer.Logs) (receiver.Logs, error) {
	cfg, ok := rawCfg.(*Config)
	if !ok {
		return nil, fmt.Errorf("expected a %s config, got %T", componentType, rawCfg)
	}
	return newReceiver(*cfg, set, next)
}
