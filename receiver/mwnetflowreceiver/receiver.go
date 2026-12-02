// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !solaris

package mwnetflowreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver"

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/netsampler/goflow2/v2/decoders/netflow"
	"github.com/netsampler/goflow2/v2/decoders/netflowlegacy"
	"github.com/netsampler/goflow2/v2/producer"
	protoproducer "github.com/netsampler/goflow2/v2/producer/proto"
	"github.com/netsampler/goflow2/v2/utils"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/receiver"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/flowagg"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/rdns"
)

// The receiver: UDP listeners decode flows with goflow2 (as the upstream
// netflowreceiver does), every decoded record goes through a buffer
// (aggregation.buffer_size) into one aggregator, and the aggregator sends each
// flow key once per flush interval as one log record. Merging happens here,
// before any log record exists, so the pipeline only carries merged flows.
//
//	listeners (workers) --> flowIn buffer --> consume --> aggregator --> send
type netflowReceiver struct {
	cfg      Config
	logger   *zap.Logger
	next     consumer.Logs
	agg      *flowagg.Aggregator
	rdns     *rdns.Resolver // nil unless reverse DNS enrichment is on
	lookup   rdns.LookupFunc
	tel      *telemetry
	jitter   bool // off in tests, for a predictable first send
	tick     time.Duration
	started  bool
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	udp      []*utils.UDPReceiver
	shutdown sync.Once

	// flowIn is the buffer between the listeners and the aggregator; stopping
	// is closed on shutdown, consumerDone when the buffer is drained.
	flowIn       chan *flowagg.Flow
	stopping     chan struct{}
	consumerDone chan struct{}
}

func newReceiver(cfg Config, set receiver.Settings, next consumer.Logs) (*netflowReceiver, error) {
	warnings := cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	for _, w := range warnings {
		set.Logger.Warn(w)
	}
	tel, err := newTelemetry(set.MeterProvider.Meter(scopeName))
	if err != nil {
		return nil, err
	}
	return &netflowReceiver{
		cfg:    cfg,
		logger: set.Logger,
		next:   next,
		tel:    tel,
		jitter: true,
		tick:   defaultTick,
		lookup: net.DefaultResolver.LookupAddr,
	}, nil
}

func (r *netflowReceiver) aggConfig() flowagg.Config {
	a := r.cfg.Aggregation
	var onNewKey func(*flowagg.Flow)
	if r.rdns != nil {
		onNewKey = func(f *flowagg.Flow) { r.rdns.Prefetch(f.SrcAddr, f.DstAddr) }
	}
	return flowagg.Config{
		OnNewKey:                 onNewKey,
		FlushInterval:            a.FlushInterval,
		Tick:                     r.tick,
		FlowContextTTL:           a.FlowContextTTL,
		PortRollupThreshold:      a.PortRollupThreshold,
		PortRollupDisabled:       a.PortRollupDisabled,
		RollupTrackerRefresh:     a.RollupTrackerRefreshInterval,
		MaxFlowsPerFlushInterval: int64(a.MaxFlowsPerFlushInterval),
		Jitter:                   r.jitter,
	}
}

func (r *netflowReceiver) Start(context.Context, component.Host) error {
	// The listeners outlive Start's context, so they get their own.
	var ctx context.Context
	ctx, r.cancel = context.WithCancel(context.Background())
	if r.cfg.ReverseDNSEnrichmentEnabled {
		r.rdns = rdns.New(rdns.Config{Lookup: r.lookup})
		r.rdns.Start()
	}
	r.agg = flowagg.New(r.aggConfig(), r.send)
	r.flowIn = make(chan *flowagg.Flow, r.cfg.Aggregation.BufferSize)
	r.stopping = make(chan struct{})
	r.consumerDone = make(chan struct{})
	go r.consume()

	for _, l := range r.cfg.Listeners {
		u, err := r.startListener(ctx, l)
		if err != nil {
			r.stopListeners()
			r.cancel()
			close(r.stopping)
			<-r.consumerDone
			if r.rdns != nil {
				r.rdns.Stop()
			}
			return fmt.Errorf("listener %s %s:%d: %w", l.Scheme, l.Hostname, l.Port, err)
		}
		r.udp = append(r.udp, u)
	}
	r.agg.Start()
	r.started = true
	return nil
}

func (r *netflowReceiver) startListener(ctx context.Context, l ListenerConfig) (*utils.UDPReceiver, error) {
	cfgm, err := (&protoproducer.ProducerConfig{}).Compile()
	if err != nil {
		return nil, err
	}
	// The sampling system remembers the sampling rate that NetFlow v9 / IPFIX
	// exporters announce in option records, per exporter.
	proto, err := protoproducer.CreateProtoProducer(cfgm, protoproducer.CreateSamplingSystem)
	if err != nil {
		return nil, err
	}
	pipeCfg := &utils.PipeConfig{Producer: &aggProducer{
		wrapped:   proto,
		namespace: l.Namespace,
		biflow:    l.EnableBiflowParsing,
		mapping:   mappingByField(l.Mapping),
		push:      r.push,
		logger:    r.logger,
		tel:       r.tel,
	}}
	var pipe utils.FlowPipe
	if isSFlow(l.Scheme) {
		pipe = utils.NewSFlowPipe(pipeCfg)
	} else {
		pipe = utils.NewNetFlowPipe(pipeCfg)
	}

	u, err := utils.NewUDPReceiver(&utils.UDPReceiverConfig{
		Sockets:          l.Sockets,
		Workers:          l.Workers,
		QueueSize:        l.QueueSize,
		ReceiverCallback: dropLogger{r.logger, r.tel},
	})
	if err != nil {
		return nil, err
	}
	r.logger.Info("Starting flow listener", zap.String("scheme", l.Scheme), zap.String("hostname", l.Hostname), zap.Int("port", l.Port))
	if err := u.Start(l.Hostname, l.Port, pipe.DecodeFlow); err != nil {
		return nil, err
	}
	r.wg.Go(func() { r.handleErrors(ctx, u) })
	return u, nil
}

// Shutdown stops the listeners (waiting at most stop_timeout), drains the
// buffer into the aggregator, then stops the aggregator, which sends every flow
// it still holds so a restart loses no traffic.
func (r *netflowReceiver) Shutdown(context.Context) error {
	r.shutdown.Do(func() {
		if r.cancel != nil {
			r.cancel()
		}
		stopped := make(chan struct{})
		go func() {
			r.stopListeners()
			r.wg.Wait()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-time.After(r.cfg.StopTimeout):
			r.logger.Warn("Flow listeners did not stop in time; packets still being decoded are dropped",
				zap.Duration("stop_timeout", r.cfg.StopTimeout))
		}
		if r.started {
			close(r.stopping)
			<-r.consumerDone
			r.agg.Stop(true)
		}
		if r.rdns != nil {
			r.rdns.Stop()
		}
	})
	return nil
}

func (r *netflowReceiver) stopListeners() {
	for _, u := range r.udp {
		if err := u.Stop(); err != nil {
			r.logger.Warn("Error stopping flow listener", zap.Error(err))
		}
	}
	r.udp = nil
}

// push queues a decoded flow for the aggregator. It waits while the buffer is
// full, as the Datadog agent does, so the listeners slow down and their own
// queues drop packets (counted in packets_dropped). On shutdown it drops.
func (r *netflowReceiver) push(f *flowagg.Flow) {
	select {
	case r.flowIn <- f:
	case <-r.stopping:
	}
}

// consume moves flows from the buffer into the aggregator until shutdown, then
// adds what is left in the buffer.
func (r *netflowReceiver) consume() {
	defer close(r.consumerDone)
	for {
		select {
		case f := <-r.flowIn:
			r.agg.Add(f)
		case <-r.stopping:
			for {
				select {
				case f := <-r.flowIn:
					r.agg.Add(f)
				default:
					return
				}
			}
		}
	}
}

// maxRecordsPerSend caps the log records in one ConsumeLogs call. A flush can
// hold every flow key (all of them at shutdown); one huge payload would spike
// memory and can exceed the exporter's or backend's request size limit.
const maxRecordsPerSend = 10000

// send is the aggregator's flush callback.
func (r *netflowReceiver) send(flushTime time.Time, flows []*flowagg.Flow, stats flowagg.FlushStats) {
	ctx := context.Background()
	r.tel.recordFlush(ctx, stats, len(r.flowIn))
	for len(flows) > 0 {
		n := min(len(flows), maxRecordsPerSend)
		if err := r.next.ConsumeLogs(ctx, buildLogs(flushTime, flows[:n], r.hostname)); err != nil {
			r.logger.Error("Failed to send flows", zap.Int("flows", n), zap.Error(err))
		}
		flows = flows[n:]
	}
}

// hostname returns the cached reverse DNS name of an address, or "".
func (r *netflowReceiver) hostname(a netip.Addr) string {
	if r.rdns == nil {
		return ""
	}
	return r.rdns.Hostname(a)
}

// handleErrors logs listener errors without stopping the receiver: a bad
// packet must not stop the others.
func (r *netflowReceiver) handleErrors(ctx context.Context, u *utils.UDPReceiver) {
	for {
		select {
		case <-ctx.Done():
			return
		case err := <-u.Errors():
			switch {
			case errors.Is(err, net.ErrClosed):
				return
			case errors.Is(err, netflow.ErrorTemplateNotFound):
				// Expected until the exporter sends its template.
				r.tel.decodeErrors.Add(ctx, 1, metric.WithAttributes(errorKindTemplate))
				r.logger.Debug("No template yet for a NetFlow v9 / IPFIX packet", zap.Error(err))
			default:
				r.tel.decodeErrors.Add(ctx, 1, metric.WithAttributes(errorKindDecode))
				r.logger.Debug("Failed to decode a flow packet", zap.Error(err))
			}
		}
	}
}

type dropLogger struct {
	logger *zap.Logger
	tel    *telemetry
}

// Dropped is called when the listener queue is full.
func (d dropLogger) Dropped(utils.Message) {
	d.tel.packetsDropped.Add(context.Background(), 1)
	d.logger.Debug("Dropped a flow packet: the listener queue is full")
}

// aggProducer decodes packets with the goflow2 proto producer and adds each
// decoded record to the aggregator instead of sending it.
type aggProducer struct {
	wrapped   producer.ProducerInterface
	namespace string
	biflow    bool
	mapping   map[uint16]*MappingConfig
	push      func(*flowagg.Flow)
	logger    *zap.Logger
	tel       *telemetry
}

func (p *aggProducer) Produce(msg any, args *producer.ProduceArgs) (set []producer.ProducerMessage, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("panic while decoding a flow packet: %v", rec)
		}
	}()
	if v5, ok := msg.(*netflowlegacy.PacketNetFlowV5); ok {
		if cerr := checkV5(v5); cerr != nil {
			return nil, cerr
		}
	}
	set, err = p.wrapped.Produce(msg, args)
	if err != nil {
		return set, err
	}
	// Fields goflow2 v2 does not decode (direction, biflow counts), one entry
	// per message.
	extras := packetExtras(msg, p.mapping)
	for i, m := range set {
		pm, ok := m.(*protoproducer.ProtoProducerMessage)
		if !ok {
			continue
		}
		f := convertFlow(pm, p.namespace)
		var rev *flowagg.Flow
		if i < len(extras) {
			rev = applyExtras(f, extras[i], p.biflow)
		}
		p.push(f)
		if rev != nil {
			p.push(rev)
		}
	}
	p.tel.flowsReceived.Add(context.Background(), int64(len(set)))
	return set, nil
}

// maxV5Records is the most records a NetFlow v5 packet can carry.
const maxV5Records = 30

// checkV5 rejects a NetFlow v5 packet whose header count is impossible and
// drops the records the packet did not contain. goflow2 sizes the record list
// from the header count and stops reading when the payload runs out, so a
// garbage packet claiming 40000 records would give 40000 empty flows.
func checkV5(p *netflowlegacy.PacketNetFlowV5) error {
	if p.Count == 0 || p.Count > maxV5Records {
		return fmt.Errorf("invalid NetFlow v5 packet: header count %d (allowed 1-%d)", p.Count, maxV5Records)
	}
	recs := p.Records
	for len(recs) > 0 && recs[len(recs)-1] == (netflowlegacy.RecordsNetFlowV5{}) {
		recs = recs[:len(recs)-1]
	}
	if len(recs) == 0 {
		return errors.New("invalid NetFlow v5 packet: no records")
	}
	p.Records = recs
	return nil
}

func mappingByField(ms []MappingConfig) map[uint16]*MappingConfig {
	if len(ms) == 0 {
		return nil
	}
	out := make(map[uint16]*MappingConfig, len(ms))
	for i := range ms {
		out[ms[i].Field] = &ms[i]
	}
	return out
}

// Commit returns the decoded messages to goflow2's pool. convertFlow copied
// everything it needs, so nothing refers to them after this.
func (p *aggProducer) Commit(set []producer.ProducerMessage) { p.wrapped.Commit(set) }

func (p *aggProducer) Close() { p.wrapped.Close() }
