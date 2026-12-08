// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package metadata // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/metadata"

import (
	"slices"
	"strings"
)

// JoinKeyValues joins a map as "key=value" pairs, sorted by key. A fixed order keeps the
// attribute value the same between collections, so the backend does not see a new series
// every interval.
func JoinKeyValues(keyValues map[string]string, separator string) string {
	keys := make([]string, 0, len(keyValues))
	for key := range keyValues {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	var joined strings.Builder
	for i, key := range keys {
		if i > 0 {
			joined.WriteString(separator)
		}
		joined.WriteString(key)
		joined.WriteString("=")
		joined.WriteString(keyValues[key])
	}
	return joined.String()
}
