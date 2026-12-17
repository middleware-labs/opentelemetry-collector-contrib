// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package mwsnmptrapreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmptrapreceiver"

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/gosnmp/gosnmp"
)

const (
	// defaultListenAddress is the Datadog agent's default (network_devices.
	// snmp_traps: bind_host 0.0.0.0, port 9162). The standard port 162 needs
	// root or CAP_NET_BIND_SERVICE.
	defaultListenAddress = "0.0.0.0:9162"
	defaultNamespace     = "default"
	defaultQueueSize     = 1000
	defaultStopTimeout   = 5 * time.Second
	maxNamespaceLength   = 100
)

// Config is the receiver's configuration. It mirrors the Datadog agent's
// network_devices.snmp_traps section.
type Config struct {
	// ListenAddress is the local UDP host:port the listener binds.
	ListenAddress string `mapstructure:"listen_address"`

	// Namespace is part of the device ID of every trap (<namespace>:<sender
	// IP>), so traps join the devices the mwsnmp receiver polls. Use the same
	// namespace as that receiver.
	Namespace string `mapstructure:"namespace"`

	// CommunityStrings are the accepted v1/v2c communities. Traps with another
	// community are dropped. Empty accepts no v1/v2c trap, as in the Datadog
	// agent; list the communities your devices send.
	CommunityStrings []string `mapstructure:"community_strings"`

	// Users are the accepted SNMPv3 users. With none, v3 traps are dropped.
	Users []UserV3 `mapstructure:"users"`

	// Tags are key:value tags added to every trap, as resource attributes.
	Tags []string `mapstructure:"tags"`

	// TrapsDB selects the databases used to name traps and variables.
	TrapsDB TrapsDBConfig `mapstructure:"traps_db"`

	// QueueSize bounds the traps waiting to be sent down the pipeline; when it
	// is full, new traps are dropped and counted.
	QueueSize int `mapstructure:"queue_size"`

	// StopTimeout bounds the wait for the listener to close on shutdown.
	StopTimeout time.Duration `mapstructure:"stop_timeout"`
}

// UserV3 is one SNMPv3 (USM) user.
type UserV3 struct {
	User         string `mapstructure:"user"`
	AuthProtocol string `mapstructure:"auth_protocol"`
	AuthKey      string `mapstructure:"auth_key"`
	PrivProtocol string `mapstructure:"priv_protocol"`
	PrivKey      string `mapstructure:"priv_key"`
}

// TrapsDBConfig selects the traps databases.
type TrapsDBConfig struct {
	// Dirs hold more database files, in the Datadog format (*.json, *.yaml or
	// *.yml, optionally gzipped), e.g. generated from your own MIBs with
	// `ddev meta snmp generate-traps-db`. They are loaded after the embedded
	// database and win for a trap defined in both.
	Dirs []string `mapstructure:"dirs"`
	// DisableBuiltin skips the embedded database (Datadog's, ~3,650 MIBs).
	DisableBuiltin bool `mapstructure:"disable_builtin"`
}

func createDefaultConfig() *Config {
	return &Config{
		ListenAddress: defaultListenAddress,
		Namespace:     defaultNamespace,
		QueueSize:     defaultQueueSize,
		StopTimeout:   defaultStopTimeout,
	}
}

// Validate checks the configuration.
func (c *Config) Validate() error {
	var errs []error
	if _, port, err := net.SplitHostPort(c.ListenAddress); err != nil || port == "" {
		errs = append(errs, fmt.Errorf("listen_address %q is not host:port", c.ListenAddress))
	}
	if err := validateNamespace(c.Namespace); err != nil {
		errs = append(errs, fmt.Errorf("namespace: %w", err))
	}
	if len(c.CommunityStrings) == 0 && len(c.Users) == 0 {
		errs = append(errs, errors.New("set community_strings (v1/v2c) or users (v3): with neither, every trap is dropped"))
	}
	for i, s := range c.CommunityStrings {
		if s == "" {
			errs = append(errs, fmt.Errorf("community_strings[%d] is empty", i))
		}
	}
	seen := map[string]bool{}
	for i, u := range c.Users {
		if err := u.validate(); err != nil {
			errs = append(errs, fmt.Errorf("users[%d]: %w", i, err))
		}
		if seen[u.User] {
			errs = append(errs, fmt.Errorf("users[%d]: user %q listed twice", i, u.User))
		}
		seen[u.User] = true
	}
	for _, tag := range c.Tags {
		k, v, ok := strings.Cut(tag, ":")
		if !ok || strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			errs = append(errs, fmt.Errorf("tags: %q is not key:value", tag))
		}
	}
	if c.QueueSize <= 0 {
		errs = append(errs, errors.New("queue_size must be positive"))
	}
	if c.StopTimeout <= 0 {
		errs = append(errs, errors.New("stop_timeout must be positive"))
	}
	return errors.Join(errs...)
}

func (u UserV3) validate() error {
	if u.User == "" {
		return errors.New("user is required")
	}
	auth, err := authProtocol(u.AuthProtocol)
	if err != nil {
		return err
	}
	priv, err := privProtocol(u.PrivProtocol)
	if err != nil {
		return err
	}
	if auth != gosnmp.NoAuth && len(u.AuthKey) < 8 {
		return errors.New("auth_key must be at least 8 characters")
	}
	if priv != gosnmp.NoPriv {
		if auth == gosnmp.NoAuth {
			return errors.New("priv_protocol needs an auth_protocol")
		}
		if len(u.PrivKey) < 8 {
			return errors.New("priv_key must be at least 8 characters")
		}
	}
	return nil
}

// authProtocol maps a protocol name, as in the Datadog agent (case-insensitive;
// empty means none).
func authProtocol(name string) (gosnmp.SnmpV3AuthProtocol, error) {
	switch strings.ToLower(name) {
	case "":
		return gosnmp.NoAuth, nil
	case "md5":
		return gosnmp.MD5, nil
	case "sha":
		return gosnmp.SHA, nil
	case "sha224":
		return gosnmp.SHA224, nil
	case "sha256":
		return gosnmp.SHA256, nil
	case "sha384":
		return gosnmp.SHA384, nil
	case "sha512":
		return gosnmp.SHA512, nil
	}
	return gosnmp.NoAuth, fmt.Errorf("unsupported auth_protocol %q (md5, sha, sha224, sha256, sha384, sha512)", name)
}

func privProtocol(name string) (gosnmp.SnmpV3PrivProtocol, error) {
	switch strings.ToLower(name) {
	case "":
		return gosnmp.NoPriv, nil
	case "des":
		return gosnmp.DES, nil
	case "aes":
		return gosnmp.AES, nil
	case "aes192":
		return gosnmp.AES192, nil
	case "aes256":
		return gosnmp.AES256, nil
	case "aes192c":
		return gosnmp.AES192C, nil
	case "aes256c":
		return gosnmp.AES256C, nil
	}
	return gosnmp.NoPriv, fmt.Errorf("unsupported priv_protocol %q (des, aes, aes192, aes256, aes192c, aes256c)", name)
}

// validateNamespace applies the Datadog agent's namespace rules.
func validateNamespace(ns string) error {
	if strings.TrimSpace(ns) == "" {
		return errors.New("cannot be empty")
	}
	if len(ns) > maxNamespaceLength {
		return fmt.Errorf("%q is longer than %d characters", ns, maxNamespaceLength)
	}
	if strings.ContainsAny(ns, "\x00\n\r\t<>") {
		return fmt.Errorf("%q contains a control character, '<' or '>'", ns)
	}
	return nil
}
