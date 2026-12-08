// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package pull

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/open-telemetry/opentelemetry-collector-contrib/internal/k8sinventory"
)

var podsGVR = schema.GroupVersionResource{Version: "v1", Resource: "pods"}

// pagedResource serves total pods in pages of the requested limit and records
// the options of every List call. expireOnce makes the first continue request
// fail with 410 Expired. Only List is implemented.
type pagedResource struct {
	dynamic.ResourceInterface
	total      int
	expireOnce bool
	// expireAlways makes every continue request fail with 410 Expired.
	expireAlways bool
	expired      bool
	calls        []metav1.ListOptions
}

func (r *pagedResource) List(_ context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	r.calls = append(r.calls, opts)
	if r.expireAlways && opts.Continue != "" {
		return nil, apierrors.NewResourceExpired("continue token expired")
	}
	if r.expireOnce && opts.Continue != "" && !r.expired {
		r.expired = true
		return nil, apierrors.NewResourceExpired("continue token expired")
	}
	start := 0
	if opts.Continue != "" {
		start, _ = strconv.Atoi(opts.Continue)
	}
	end := r.total
	if opts.Limit > 0 && start+int(opts.Limit) < r.total {
		end = start + int(opts.Limit)
	}
	list := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "v1", "kind": "PodList"}}
	for i := start; i < end; i++ {
		list.Items = append(list.Items, *generatePod(fmt.Sprintf("pod%d", i), "default", nil, strconv.Itoa(i+1)))
	}
	if end < r.total {
		list.SetContinue(strconv.Itoa(end))
	}
	return list, nil
}

func pageObserver(t *testing.T, pageSize int64) (*Observer, *[]int) {
	t.Helper()
	var pages []int
	obs, err := New(nil, Config{
		Config:   k8sinventory.Config{Gvr: podsGVR},
		PageSize: pageSize,
	}, zap.NewNop(), func(list *unstructured.UnstructuredList) { pages = append(pages, len(list.Items)) })
	require.NoError(t, err)
	return obs, &pages
}

func TestPullAllPages(t *testing.T) {
	res := &pagedResource{total: 1201}
	obs, pages := pageObserver(t, 500)

	obs.pullAll(t.Context(), res, metav1.ListOptions{})
	calls := &res.calls

	assert.Equal(t, []int{500, 500, 201}, *pages, "each page is handed over on its own")
	require.Len(t, *calls, 3)
	for _, c := range *calls {
		assert.Equal(t, int64(500), c.Limit)
	}
	assert.Equal(t, []string{"", "500", "1000"}, []string{(*calls)[0].Continue, (*calls)[1].Continue, (*calls)[2].Continue})
}

func TestPullAllUnpaged(t *testing.T) {
	res := &pagedResource{total: 1201}
	obs, pages := pageObserver(t, 0)

	obs.pullAll(t.Context(), res, metav1.ListOptions{})
	calls := &res.calls

	assert.Equal(t, []int{1201}, *pages)
	require.Len(t, *calls, 1)
	assert.Zero(t, (*calls)[0].Limit)
}

func TestPullAllDropsResourceVersionOnContinue(t *testing.T) {
	res := &pagedResource{total: 3}
	calls := &res.calls
	obs, pages := pageObserver(t, 2)

	obs.pullAll(t.Context(), res, metav1.ListOptions{
		ResourceVersion:      "42",
		ResourceVersionMatch: metav1.ResourceVersionMatchExact,
	})

	assert.Equal(t, []int{2, 1}, *pages)
	require.Len(t, *calls, 2)
	assert.Equal(t, "42", (*calls)[0].ResourceVersion, "the first page pins the snapshot")
	assert.Equal(t, metav1.ResourceVersionMatchExact, (*calls)[0].ResourceVersionMatch)
	assert.Empty(t, (*calls)[1].ResourceVersion, "a continue request must not carry a resourceVersion")
	assert.Empty(t, (*calls)[1].ResourceVersionMatch)
}

func TestPullAllRestartsOnceWhenContinueExpires(t *testing.T) {
	res := &pagedResource{total: 5, expireOnce: true}
	obs, pages := pageObserver(t, 2)

	obs.pullAll(t.Context(), res, metav1.ListOptions{})
	calls := &res.calls

	// page 1, expired continue, then a full restart: pages 1, 2, 3.
	assert.Equal(t, []int{2, 2, 2, 1}, *pages)
	assert.Len(t, *calls, 5)
}

func observedPageObserver(t *testing.T, pageSize int64) (*Observer, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zapcore.WarnLevel)
	obs, err := New(nil, Config{
		Config:   k8sinventory.Config{Gvr: podsGVR},
		PageSize: pageSize,
	}, zap.New(core), func(*unstructured.UnstructuredList) {})
	require.NoError(t, err)
	return obs, logs
}

func TestPullAllWarnsWhenIncomplete(t *testing.T) {
	res := &pagedResource{total: 5, expireAlways: true}
	obs, logs := observedPageObserver(t, 2)

	obs.pullAll(t.Context(), res, metav1.ListOptions{})

	// page 1, expired continue, restart: page 1 again, expired again -> give up.
	incomplete := logs.FilterMessageSnippet("pull ended incomplete").All()
	require.Len(t, incomplete, 1)
	fields := incomplete[0].ContextMap()
	assert.Equal(t, int64(2), fields["pages_sent"])
	assert.Equal(t, int64(4), fields["objects_sent"])
	assert.Equal(t, 1, logs.FilterMessageSnippet("restarting the list").Len(), "the list is restarted only once")
	assert.Zero(t, logs.FilterMessageSnippet("took longer than expected").Len())
}

func TestPullAllNoWarningWhenFirstPageFails(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	obs, err := New(nil, Config{Config: k8sinventory.Config{Gvr: podsGVR}, PageSize: 2}, zap.New(core), nil)
	require.NoError(t, err)

	obs.pullAll(t.Context(), &failingResource{}, metav1.ListOptions{})

	assert.Zero(t, logs.FilterMessageSnippet("pull ended incomplete").Len(), "nothing was sent, so the pull is not incomplete")
	assert.Equal(t, 1, logs.FilterMessageSnippet("error in pulling object").Len())
}

func TestPullAllWarnsWhenSlow(t *testing.T) {
	old := slowPullThreshold
	slowPullThreshold = -1 // every pull counts as slow
	t.Cleanup(func() { slowPullThreshold = old })

	res := &pagedResource{total: 5}
	obs, logs := observedPageObserver(t, 2)

	obs.pullAll(t.Context(), res, metav1.ListOptions{})

	slow := logs.FilterMessageSnippet("took longer than expected").All()
	require.Len(t, slow, 1)
	assert.Equal(t, int64(3), slow[0].ContextMap()["pages"])
	assert.Equal(t, int64(5), slow[0].ContextMap()["objects"])
}

func TestPullAllNoWarningsWhenFastAndComplete(t *testing.T) {
	res := &pagedResource{total: 5}
	obs, logs := observedPageObserver(t, 2)

	obs.pullAll(t.Context(), res, metav1.ListOptions{})

	assert.Zero(t, logs.Len())
}

type failingResource struct{ dynamic.ResourceInterface }

func (*failingResource) List(context.Context, metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	return nil, errors.New("connection refused")
}
