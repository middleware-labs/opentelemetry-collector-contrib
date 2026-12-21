// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package mwsnmptrapreceiver receives SNMP traps and informs (v1, v2c, v3) and
// emits each as a log record, with trap and variable names resolved from a
// traps database and the sending device identified like the mwsnmp receiver
// (device_id = <namespace>:<sender IP>). It follows the Datadog agent's
// network_devices.snmp_traps.
package mwsnmptrapreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmptrapreceiver"
