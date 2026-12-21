// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package trapsdb resolves SNMP trap and variable OIDs to names using a
// "traps database": MIB files compiled ahead of time into JSON or YAML. It is
// the same format, lookup and file precedence as the Datadog agent
// (comp/snmptraps/oidresolver), so the database Datadog ships, and files
// customers generate with Datadog's `ddev meta snmp generate-traps-db`, work
// unchanged. No MIB is parsed at runtime.
package trapsdb // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmptrapreceiver/internal/trapsdb"

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"
)

// builtin is the traps database the Datadog agent ships
// (conf.d/snmp.d/traps_db/dd_traps_db.json.gz): about 3,650 MIBs, 67,000 traps
// and 40,000 variables.
//
//go:embed dd_traps_db.json.gz
var builtin []byte

// BuiltinName is the file name of the embedded database. User files are loaded
// after it, so they win for a trap OID defined in both.
const BuiltinName = "dd_traps_db.json.gz"

// ddFilePrefix marks Datadog-provided files, loaded before user files.
const ddFilePrefix = "dd_traps_db"

// VariableMetadata describes one trap variable.
type VariableMetadata struct {
	Name        string         `yaml:"name" json:"name"`
	Description string         `yaml:"descr" json:"descr"`
	Enumeration map[int]string `yaml:"enum" json:"enum"`
	Bits        map[int]string `yaml:"bits" json:"bits"`
	// isNode marks a variable that is also the parent of other variables: it is
	// never used as a match when climbing the OID tree.
	isNode bool
}

// TrapMetadata describes one trap (notification).
type TrapMetadata struct {
	Name        string `yaml:"name" json:"name"`
	MIBName     string `yaml:"mib" json:"mib"`
	Description string `yaml:"descr" json:"descr"`
	// vars are the variables of the file the trap was defined in.
	vars map[string]VariableMetadata
}

type fileContent struct {
	Traps     map[string]TrapMetadata     `yaml:"traps" json:"traps"`
	Variables map[string]VariableMetadata `yaml:"vars" json:"vars"`
}

// neverMatch are top-level OID tree nodes that must never resolve a variable.
var neverMatch = []string{"1.3.6.1.4.1", "1.3.6.1.4", "1.3.6.1", "1.3.6", "1.3", "1"}

// DB is an in-memory traps database. It is read-only after Load.
type DB struct {
	traps map[string]TrapMetadata
	files []string
}

// Options selects the files to load.
type Options struct {
	// DisableBuiltin skips the embedded Datadog database.
	DisableBuiltin bool
	// Dirs hold more database files (*.json, *.yaml, *.yml, optionally .gz).
	Dirs []string
}

// Load builds a database from the embedded file and the given directories. A
// file that cannot be parsed is reported in the returned warnings and skipped,
// as in the Datadog agent; an unreadable directory is an error.
func Load(opts Options) (*DB, []error, error) {
	db := &DB{traps: map[string]TrapMetadata{}}
	var warnings []error

	type source struct {
		name string
		read func() (io.ReadCloser, error)
	}
	var dd, user []source

	if !opts.DisableBuiltin {
		dd = append(dd, source{BuiltinName, func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(builtin)), nil
		}})
	}
	for _, dir := range opts.Dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, nil, fmt.Errorf("traps_db: read %s: %w", dir, err)
		}
		for _, e := range entries {
			if e.IsDir() || !isDBFile(e.Name()) {
				continue
			}
			path := filepath.Join(dir, e.Name())
			s := source{path, func() (io.ReadCloser, error) { return os.Open(path) }}
			if strings.HasPrefix(e.Name(), ddFilePrefix) {
				dd = append(dd, s)
			} else {
				user = append(user, s)
			}
		}
	}
	byName := func(s []source) {
		sort.SliceStable(s, func(i, j int) bool {
			return strings.ToLower(filepath.Base(s[i].name)) < strings.ToLower(filepath.Base(s[j].name))
		})
	}
	byName(dd)
	byName(user)

	for _, s := range append(dd, user...) {
		if err := db.loadSource(s.name, s.read); err != nil {
			warnings = append(warnings, fmt.Errorf("traps_db: %s: %w", s.name, err))
			continue
		}
		db.files = append(db.files, s.name)
	}
	if len(db.files) == 0 {
		return nil, warnings, errors.New("traps_db: no database file loaded")
	}
	return db, warnings, nil
}

func isDBFile(name string) bool {
	name = strings.TrimSuffix(strings.ToLower(name), ".gz")
	return strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml")
}

func (db *DB) loadSource(name string, open func() (io.ReadCloser, error)) error {
	rc, err := open()
	if err != nil {
		return err
	}
	defer rc.Close()
	var r io.Reader = rc
	if strings.HasSuffix(strings.ToLower(name), ".gz") {
		gz, err := gzip.NewReader(rc)
		if err != nil {
			return fmt.Errorf("gunzip: %w", err)
		}
		defer gz.Close()
		r = gz
		name = name[:len(name)-3]
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	var content fileContent
	if strings.HasSuffix(strings.ToLower(name), ".json") {
		err = json.Unmarshal(data, &content)
	} else {
		err = yaml.Unmarshal(data, &content)
	}
	if err != nil {
		return err
	}
	db.add(content)
	return nil
}

// add merges one file. Its traps point at its own variables; a later file wins
// for a trap OID defined twice.
func (db *DB) add(content fileContent) {
	oids := make([]string, 0, len(content.Variables))
	normalized := make(map[string]VariableMetadata, len(content.Variables))
	for oid, v := range content.Variables {
		if !ValidOID(oid) {
			continue
		}
		oid = NormalizeOID(oid)
		oids = append(oids, oid)
		normalized[oid] = v
	}
	// An OID that is also the prefix of another OID of the file is a node of the
	// tree: sorted, a node is immediately followed by one of its children.
	sort.Strings(oids)
	vars := make(map[string]VariableMetadata, len(oids)+len(neverMatch))
	for i, oid := range oids {
		v := normalized[oid]
		v.isNode = i+1 < len(oids) && strings.HasPrefix(oids[i+1], oid+".")
		vars[oid] = v
	}
	for _, oid := range neverMatch {
		vars[oid] = VariableMetadata{Name: "unknown", isNode: true}
	}
	for oid, t := range content.Traps {
		if !ValidOID(oid) {
			continue
		}
		t.vars = vars
		db.traps[NormalizeOID(oid)] = t
	}
}

// Files lists the loaded files, in load order.
func (db *DB) Files() []string { return db.files }

// Traps is the number of traps known.
func (db *DB) Traps() int { return len(db.traps) }

// Trap returns the metadata of a trap OID.
func (db *DB) Trap(trapOID string) (TrapMetadata, bool) {
	t, ok := db.traps[strings.TrimSuffix(NormalizeOID(trapOID), ".0")]
	return t, ok
}

// Variable returns the metadata of a variable of a trap. A table column's
// variable is found from an instance OID by climbing the tree: ifOperStatus.5
// resolves to ifOperStatus.
func (db *DB) Variable(trapOID, varOID string) (VariableMetadata, bool) {
	t, ok := db.Trap(trapOID)
	if !ok {
		return VariableMetadata{}, false
	}
	oid := strings.TrimSuffix(NormalizeOID(varOID), ".0")
	for {
		if v, ok := t.vars[oid]; ok {
			if v.isNode {
				return VariableMetadata{}, false
			}
			return v, true
		}
		i := strings.LastIndex(oid, ".")
		if i < 0 {
			return VariableMetadata{}, false
		}
		oid = oid[:i]
	}
}

// NormalizeOID drops a leading dot.
func NormalizeOID(oid string) string { return strings.TrimLeft(oid, ".") }

// ValidOID reports whether s is a dotted numeric OID.
func ValidOID(s string) bool {
	var prev rune
	for _, c := range s {
		if c != '.' && !unicode.IsDigit(c) {
			return false
		}
		if c == '.' && prev == '.' {
			return false
		}
		prev = c
	}
	return s != "" && prev != '.'
}
