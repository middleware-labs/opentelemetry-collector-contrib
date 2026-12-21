// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package trapsdb

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuiltin(t *testing.T) {
	db, warnings, err := Load(Options{})
	require.NoError(t, err)
	require.Empty(t, warnings)
	assert.Greater(t, db.Traps(), 60000, "the Datadog database has ~67,000 traps")

	trap, ok := db.Trap(".1.3.6.1.6.3.1.1.5.3.0")
	require.True(t, ok, "leading dot and trailing .0 are ignored")
	assert.Equal(t, "linkDown", trap.Name)
	assert.Equal(t, "IF-MIB", trap.MIBName)

	v, ok := db.Variable("1.3.6.1.6.3.1.1.5.3", "1.3.6.1.2.1.2.2.1.8.12")
	require.True(t, ok, "a table instance resolves to its column")
	assert.Equal(t, "ifOperStatus", v.Name)
	assert.Equal(t, "down", v.Enumeration[2])

	_, ok = db.Variable("1.3.6.1.6.3.1.1.5.3", "1.3.6.1.4.1.424242.1")
	assert.False(t, ok, "climbing stops at the enterprises node")
	_, ok = db.Variable("1.2.3.4", "1.3.6.1.2.1.2.2.1.8.1")
	assert.False(t, ok, "unknown trap")
}

func TestNodesNeverMatch(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.json"), []byte(`{
		"traps": {"1.9.9.0.1": {"name": "t", "mib": "M"}},
		"vars":  {"1.9.9.1": {"name": "parent"}, "1.9.9.1.5": {"name": "child"}, "1.9.9.2": {"name": "leaf"}}
	}`), 0o600))
	db, _, err := Load(Options{DisableBuiltin: true, Dirs: []string{dir}})
	require.NoError(t, err)

	v, ok := db.Variable("1.9.9.0.1", "1.9.9.1.5.7")
	require.True(t, ok)
	assert.Equal(t, "child", v.Name)
	_, ok = db.Variable("1.9.9.0.1", "1.9.9.1.6")
	assert.False(t, ok, "an OID that is also a parent is a node, never a match")
	v, ok = db.Variable("1.9.9.0.1", "1.9.9.2.3")
	require.True(t, ok)
	assert.Equal(t, "leaf", v.Name)
}

func TestBadFileSkipped(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bad.json"), []byte(`{not json`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.txt"), []byte(`ignored`), 0o600))
	db, warnings, err := Load(Options{Dirs: []string{dir}})
	require.NoError(t, err)
	assert.Len(t, warnings, 1)
	assert.Equal(t, []string{BuiltinName}, db.Files())

	_, _, err = Load(Options{DisableBuiltin: true, Dirs: []string{dir}})
	assert.Error(t, err, "nothing loaded")
	_, _, err = Load(Options{Dirs: []string{filepath.Join(dir, "missing")}})
	assert.Error(t, err)
}
