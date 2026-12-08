// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package pull // import "github.com/open-telemetry/opentelemetry-collector-contrib/internal/k8sinventory/pull"

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/open-telemetry/opentelemetry-collector-contrib/internal/k8sinventory"
)

type Config struct {
	k8sinventory.Config
	Interval time.Duration
	// PageSize is the number of objects requested per List call. Each page is
	// handed to the handler on its own, so memory is bounded by the page size
	// rather than by the number of objects in the cluster. Zero lists
	// everything in one call.
	PageSize int64
}

type Observer struct {
	config Config

	client dynamic.Interface
	logger *zap.Logger

	handlePullObjectsFunc func(objects *unstructured.UnstructuredList)
}

func New(client dynamic.Interface, config Config, logger *zap.Logger, handlePullObjectsFunc func(objects *unstructured.UnstructuredList)) (*Observer, error) {
	o := &Observer{
		client:                client,
		config:                config,
		logger:                logger,
		handlePullObjectsFunc: handlePullObjectsFunc,
	}
	return o, nil
}

func (o *Observer) Start(ctx context.Context, wg *sync.WaitGroup) (chan struct{}, error) {
	resource := o.client.Resource(o.config.Gvr)
	o.logger.Info("Started collecting",
		zap.Any("gvr", o.config.Gvr),
		zap.Any("mode", "pull"),
		zap.Any("namespaces", o.config.Namespaces))

	stopperChan := make(chan struct{})

	if len(o.config.Namespaces) == 0 {
		wg.Add(1)
		go o.startPull(ctx, resource, stopperChan, wg)
	} else {
		for _, ns := range o.config.Namespaces {
			wg.Add(1)
			go o.startPull(ctx, resource.Namespace(ns), stopperChan, wg)
		}
	}

	return stopperChan, nil
}

func (o *Observer) startPull(ctx context.Context, resource dynamic.ResourceInterface, stopperChan chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()

	ticker := newTicker(ctx, o.config.Interval)
	listOption := metav1.ListOptions{
		FieldSelector: o.config.FieldSelector,
		LabelSelector: o.config.LabelSelector,
	}

	if o.config.ResourceVersion != "" {
		listOption.ResourceVersion = o.config.ResourceVersion
		listOption.ResourceVersionMatch = metav1.ResourceVersionMatchExact
	}

	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			o.pullAll(ctx, resource, listOption)
		case <-stopperChan:
			return
		case <-ctx.Done():
			return
		}
	}
}

// slowPullThreshold is how long listing one kind may take before a warning is
// logged. It is below the ~5 minute lifetime of a continue token, so the
// warning shows up before paging starts failing. A variable for tests.
var slowPullThreshold = 3 * time.Minute

// pullAll lists every object, one page at a time, and hands each non-empty
// page to the handler before requesting the next one.
func (o *Observer) pullAll(ctx context.Context, resource dynamic.ResourceInterface, firstPage metav1.ListOptions) {
	firstPage.Limit = o.config.PageSize
	opts := firstPage
	restarted := false
	start := time.Now()
	pages, sent := 0, 0
	defer func() {
		if d := time.Since(start); d > slowPullThreshold {
			o.logger.Warn("pull took longer than expected; the continue token may expire before the list finishes",
				zap.String("resource", o.config.Gvr.String()),
				zap.Duration("duration", d),
				zap.Int("pages", pages),
				zap.Int("objects", sent))
		}
	}()
	for {
		objects, err := resource.List(ctx, opts)
		if err != nil {
			// A continue token expires when etcd compacts past it. Start over
			// once rather than waiting a whole interval for the next pull.
			if opts.Continue != "" && apierrors.IsResourceExpired(err) && !restarted {
				o.logger.Warn("continue token expired while paging, restarting the list",
					zap.String("resource", o.config.Gvr.String()))
				restarted = true
				opts = firstPage
				continue
			}
			if pages > 0 {
				o.logger.Warn("pull ended incomplete; the remaining objects are sent at the next interval",
					zap.String("resource", o.config.Gvr.String()),
					zap.Int("pages_sent", pages),
					zap.Int("objects_sent", sent),
					zap.Error(err))
				return
			}
			o.logger.Error("error in pulling object",
				zap.String("resource", o.config.Gvr.String()),
				zap.Error(err))
			return
		}
		if len(objects.Items) > 0 && o.handlePullObjectsFunc != nil {
			o.handlePullObjectsFunc(objects)
		}
		pages++
		sent += len(objects.Items)
		next := objects.GetContinue()
		if next == "" {
			return
		}
		// The API server rejects a resourceVersion together with a continue
		// token; the token already pins the snapshot.
		opts = firstPage
		opts.ResourceVersion = ""
		opts.ResourceVersionMatch = ""
		opts.Continue = next
	}
}

// Start ticking immediately.
// Ref: https://stackoverflow.com/questions/32705582/how-to-get-time-tick-to-tick-immediately
func newTicker(ctx context.Context, repeat time.Duration) *time.Ticker {
	ticker := time.NewTicker(repeat)
	oc := ticker.C
	nc := make(chan time.Time, 1)
	go func() {
		nc <- time.Now()
		for {
			select {
			case tm := <-oc:
				nc <- tm
			case <-ctx.Done():
				return
			}
		}
	}()

	ticker.C = nc
	return ticker
}
