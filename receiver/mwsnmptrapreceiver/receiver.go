// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package mwsnmptrapreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmptrapreceiver"

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"os"
	"sync"
	"time"

	"github.com/gosnmp/gosnmp"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/receiver"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmptrapreceiver/internal/trapsdb"
)

// snmpReceiver listens for SNMP traps and informs and emits each as a log
// record. Its listener is the Datadog agent's (comp/snmptraps/listener): one
// gosnmp TrapListener on UDP, set up as SNMPv3 with a USM table when users are
// configured, which then also accepts v1 and v2c.
type snmpReceiver struct {
	cfg    Config
	set    receiver.Settings
	next   consumer.Logs
	logger *zap.Logger

	listener *gosnmp.TrapListener
	queue    chan trap
	format   *formatter
	tel      *telemetry

	cancel context.CancelFunc
	done   chan struct{}
	stopMu sync.Mutex
}

func newReceiver(cfg Config, set receiver.Settings, next consumer.Logs) (*snmpReceiver, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	tel, err := newTelemetry(set.MeterProvider.Meter(scopeName))
	if err != nil {
		return nil, err
	}
	return &snmpReceiver{cfg: cfg, set: set, next: next, logger: set.Logger, tel: tel}, nil
}

// Start loads the traps database, binds the listener and starts the worker
// that sends traps down the pipeline.
func (r *snmpReceiver) Start(_ context.Context, _ component.Host) error {
	db, warnings, err := trapsdb.Load(trapsdb.Options{
		DisableBuiltin: r.cfg.TrapsDB.DisableBuiltin,
		Dirs:           r.cfg.TrapsDB.Dirs,
	})
	for _, w := range warnings {
		r.logger.Warn("skipping traps database file", zap.Error(w))
	}
	if err != nil {
		return err
	}
	r.logger.Info("loaded traps database", zap.Strings("files", db.Files()), zap.Int("traps", db.Traps()))
	r.format = newFormatter(db, r.cfg.Namespace, r.cfg.Tags)

	params, err := r.snmpParams()
	if err != nil {
		return err
	}
	r.listener = gosnmp.NewTrapListener()
	r.listener.Params = params
	r.listener.OnNewTrap = r.receive
	r.queue = make(chan trap, r.cfg.QueueSize)

	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.done = make(chan struct{})
	go r.work(ctx)

	listenErr := make(chan error, 1)
	go func() {
		if err := r.listener.Listen(r.cfg.ListenAddress); err != nil {
			listenErr <- err
		}
	}()
	select {
	case <-r.listener.Listening():
		r.logger.Info("listening for SNMP traps", zap.String("address", r.cfg.ListenAddress))
		return nil
	case err := <-listenErr:
		cancel()
		<-r.done
		return fmt.Errorf("listen for SNMP traps on %s: %w", r.cfg.ListenAddress, err)
	case <-time.After(r.cfg.StopTimeout):
		cancel()
		<-r.done
		return fmt.Errorf("listen for SNMP traps on %s: timed out", r.cfg.ListenAddress)
	}
}

// Shutdown closes the listener, then sends what is already queued.
func (r *snmpReceiver) Shutdown(ctx context.Context) error {
	r.stopMu.Lock()
	defer r.stopMu.Unlock()
	if r.listener == nil {
		return nil
	}
	closed := make(chan struct{})
	go func() {
		r.listener.Close()
		close(closed)
	}()
	var errs []error
	select {
	case <-closed:
		// No more callbacks: let the worker drain what is queued.
		close(r.queue)
	case <-time.After(r.cfg.StopTimeout):
		// The listener may still call receive, so the queue stays open; stop
		// the worker instead, dropping what is queued.
		errs = append(errs, fmt.Errorf("closing the SNMP trap listener timed out after %s", r.cfg.StopTimeout))
		r.cancel()
	}
	select {
	case <-r.done:
	case <-ctx.Done():
		r.cancel()
		errs = append(errs, ctx.Err())
	}
	r.listener = nil
	return errors.Join(errs...)
}

// receive runs on the listener's goroutine. It checks the community (v1/v2c;
// gosnmp has already authenticated v3) and queues the trap without blocking.
func (r *snmpReceiver) receive(p *gosnmp.SnmpPacket, addr *net.UDPAddr) {
	ctx := context.Background()
	version := attribute.String("snmp_version", versionTag(p.Version))
	r.tel.received.Add(ctx, 1, metric.WithAttributes(version))
	if p.Version != gosnmp.Version3 && !r.knownCommunity(p.Community) {
		r.tel.dropped.Add(ctx, 1, metric.WithAttributes(reasonCommunity))
		r.logger.Debug("dropping trap with an unknown community", zap.String("peer", addr.String()))
		return
	}
	select {
	case r.queue <- trap{packet: p, addr: addr, received: time.Now()}:
	default:
		r.tel.dropped.Add(ctx, 1, metric.WithAttributes(reasonQueueFull))
	}
}

func (r *snmpReceiver) knownCommunity(c string) bool {
	for _, known := range r.cfg.CommunityStrings {
		if subtle.ConstantTimeCompare([]byte(known), []byte(c)) == 1 {
			return true
		}
	}
	return false
}

// work turns queued traps into log records, one ConsumeLogs call per trap.
func (r *snmpReceiver) work(ctx context.Context) {
	defer close(r.done)
	for {
		select {
		case <-ctx.Done():
			return
		case t, ok := <-r.queue:
			if !ok {
				return
			}
			r.emit(ctx, t)
		}
	}
}

func (r *snmpReceiver) emit(ctx context.Context, t trap) {
	ld := plog.NewLogs()
	stats, err := r.format.append(ld, t, scopeName)
	if err != nil {
		r.tel.dropped.Add(ctx, 1, metric.WithAttributes(reasonMalformed))
		r.logger.Debug("dropping malformed trap", zap.String("peer", t.addr.String()), zap.Error(err))
		return
	}
	if stats.trapNotEnriched {
		r.tel.trapsNotEnriched.Add(ctx, 1)
	}
	if stats.varsNotEnriched > 0 {
		r.tel.varsNotEnriched.Add(ctx, int64(stats.varsNotEnriched))
	}
	if err := r.next.ConsumeLogs(ctx, ld); err != nil {
		r.tel.dropped.Add(ctx, 1, metric.WithAttributes(reasonPipeline))
		r.logger.Debug("pipeline rejected a trap", zap.Error(err))
		return
	}
	r.tel.emitted.Add(ctx, 1)
}

// snmpParams configures the listener like the Datadog agent: plain v2c when no
// v3 user is set, else v3 with a USM table (which accepts v1 and v2c too) and
// an engine ID derived from the host name, needed to acknowledge v3 informs.
func (r *snmpReceiver) snmpParams() (*gosnmp.GoSNMP, error) {
	if len(r.cfg.Users) == 0 {
		return &gosnmp.GoSNMP{Transport: "udp", Version: gosnmp.Version2c}, nil
	}
	table := gosnmp.NewSnmpV3SecurityParametersTable(gosnmp.NewLogger(nil))
	for _, u := range r.cfg.Users {
		auth, err := authProtocol(u.AuthProtocol)
		if err != nil {
			return nil, err
		}
		priv, err := privProtocol(u.PrivProtocol)
		if err != nil {
			return nil, err
		}
		if err := table.Add(u.User, &gosnmp.UsmSecurityParameters{
			UserName:                 u.User,
			AuthenticationProtocol:   auth,
			AuthenticationPassphrase: u.AuthKey,
			PrivacyProtocol:          priv,
			PrivacyPassphrase:        u.PrivKey,
		}); err != nil {
			return nil, fmt.Errorf("users: %s: %w", u.User, err)
		}
	}
	return &gosnmp.GoSNMP{
		Transport:                   "udp",
		Version:                     gosnmp.Version3,
		SecurityModel:               gosnmp.UserSecurityModel,
		SecurityParameters:          &gosnmp.UsmSecurityParameters{AuthoritativeEngineID: engineID()},
		TrapSecurityParametersTable: table,
	}, nil
}

// engineID is stable per host: 0x80ffffffff followed by a hash of the host
// name, as the Datadog agent derives it.
func engineID() string {
	host, _ := os.Hostname()
	if host == "" {
		host = "unknown-host"
	}
	h := fnv.New128()
	_, _ = h.Write([]byte(host))
	return string(h.Sum([]byte{0x80, 0xff, 0xff, 0xff, 0xff}))
}
