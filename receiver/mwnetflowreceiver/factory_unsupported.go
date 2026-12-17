// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build solaris

package mwnetflowreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver"

import (
	"context"
	"errors"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/receiver"
)

var componentType = component.MustNewType("mwnetflow")

// NewFactory returns a factory whose receiver fails to start: goflow2's UDP
// listener does not build on Solaris.
func NewFactory() receiver.Factory {
	return receiver.NewFactory(
		componentType,
		func() component.Config { return createDefaultConfig() },
		receiver.WithLogs(func(context.Context, receiver.Settings, component.Config, consumer.Logs) (receiver.Logs, error) {
			return nil, errors.New("the mwnetflow receiver is not supported on solaris")
		}, component.StabilityLevelAlpha),
	)
}
