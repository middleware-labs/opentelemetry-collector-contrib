// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package metadata

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestJoinKeyValues(t *testing.T) {
	tests := []struct {
		name      string
		keyValues map[string]string
		want      string
	}{
		{name: "nil", keyValues: nil, want: ""},
		{name: "one pair", keyValues: map[string]string{"app": "web"}, want: "app=web"},
		{
			name:      "sorted by key",
			keyValues: map[string]string{"tier": "frontend", "app": "web", "env": "prod", "team": "platform", "zone": "a"},
			want:      "app=web&env=prod&team=platform&tier=frontend&zone=a",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Map iteration order changes between runs, so join several times.
			for range 20 {
				assert.Equal(t, tt.want, JoinKeyValues(tt.keyValues, "&"))
			}
		})
	}
}
