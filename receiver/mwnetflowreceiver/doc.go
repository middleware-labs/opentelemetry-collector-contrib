// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package mwnetflowreceiver receives NetFlow v5, v9, IPFIX and sFlow, merges
// the records per flow key over a flush interval (5 minutes by default) with
// ephemeral port rollup and an optional top-N, as the Datadog agent does, and
// sends each merged flow as one log record.
package mwnetflowreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver"
