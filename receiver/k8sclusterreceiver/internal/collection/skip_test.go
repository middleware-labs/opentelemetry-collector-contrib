// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package collection

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/receiver/receivertest"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/gvk"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/metadata"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/testutils"
)

var now = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

func timeAgo(d time.Duration) metav1.Time { return metav1.NewTime(now.Add(-d)) }

func newReplicaSet(name string, desired *int32, current int32) *appsv1.ReplicaSet {
	return &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name + "-uid")},
		Spec:       appsv1.ReplicaSetSpec{Replicas: desired},
		Status:     appsv1.ReplicaSetStatus{Replicas: current},
	}
}

func newJob(name string, active int32, completedAgo, failedAgo time.Duration) *batchv1.Job {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name + "-uid")},
		Status:     batchv1.JobStatus{Active: active},
	}
	if completedAgo > 0 {
		completed := timeAgo(completedAgo)
		job.Status.CompletionTime = &completed
	}
	if failedAgo > 0 {
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: timeAgo(failedAgo)}}
	}
	return job
}

func newPod(name string, phase corev1.PodPhase, createdAgo time.Duration, containersFinishedAgo ...time.Duration) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name + "-uid"), CreationTimestamp: timeAgo(createdAgo)},
		Status:     corev1.PodStatus{Phase: phase},
	}
	for _, finishedAgo := range containersFinishedAgo {
		p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{FinishedAt: timeAgo(finishedAgo)}},
		})
	}
	return p
}

func TestSkipReplicaSet(t *testing.T) {
	zero, one := int32(0), int32(1)
	tests := []struct {
		name string
		rs   *appsv1.ReplicaSet
		want bool
	}{
		{name: "old revision without pods", rs: newReplicaSet("old", &zero, 0), want: true},
		{name: "scaled down, pods still counted", rs: newReplicaSet("draining", &zero, 1), want: false},
		{name: "running", rs: newReplicaSet("current", &one, 1), want: false},
		{name: "replicas unset means 1", rs: newReplicaSet("default", nil, 0), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, SkipRules{IdleReplicaSets: true}.skipReplicaSet(tt.rs))
			assert.False(t, SkipRules{}.skipReplicaSet(tt.rs), "off by default")
		})
	}
}

func TestSkipJob(t *testing.T) {
	tests := []struct {
		name string
		job  *batchv1.Job
		want bool
	}{
		{name: "succeeded 2h ago", job: newJob("old-success", 0, 2*time.Hour, 0), want: true},
		{name: "failed 2h ago", job: newJob("old-failure", 0, 0, 2*time.Hour), want: true},
		{name: "succeeded 10m ago", job: newJob("recent-success", 0, 10*time.Minute, 0), want: false},
		{name: "failed 10m ago", job: newJob("recent-failure", 0, 0, 10*time.Minute), want: false},
		{name: "running", job: newJob("running", 1, 0, 0), want: false},
		{name: "suspended, never finished", job: newJob("suspended", 0, 0, 0), want: false},
		{name: "finished long ago, pods still active", job: newJob("active", 1, 2*time.Hour, 0), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, SkipRules{FinishedJobRetention: time.Hour}.skipJob(tt.job, now))
			assert.False(t, SkipRules{}.skipJob(tt.job, now), "off by default")
		})
	}
}

func TestSkipPod(t *testing.T) {
	tests := []struct {
		name string
		pod  *corev1.Pod
		want bool
	}{
		{name: "succeeded 2h ago", pod: newPod("done", corev1.PodSucceeded, 3*time.Hour, 2*time.Hour), want: true},
		{name: "failed 2h ago", pod: newPod("failed", corev1.PodFailed, 3*time.Hour, 2*time.Hour), want: true},
		{name: "latest container finished 10m ago", pod: newPod("recent", corev1.PodSucceeded, 3*time.Hour, 2*time.Hour, 10*time.Minute), want: false},
		{name: "rejected 2h ago, no containers ran", pod: newPod("rejected", corev1.PodFailed, 2*time.Hour), want: true},
		{name: "rejected 10m ago, no containers ran", pod: newPod("rejected-recent", corev1.PodFailed, 10*time.Minute), want: false},
		{name: "running for days", pod: newPod("running", corev1.PodRunning, 72*time.Hour), want: false},
		{name: "pending", pod: newPod("pending", corev1.PodPending, 72*time.Hour), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, SkipRules{FinishedPodRetention: time.Hour}.skipPod(tt.pod, now))
			assert.False(t, SkipRules{}.skipPod(tt.pod, now), "off by default")
		})
	}
}

// The collector leaves out the objects the rules skip, and reports everything without rules.
func TestCollectMetricDataSkipsIdleObjects(t *testing.T) {
	zero, one := int32(0), int32(1)
	ms := metadata.NewStore()
	ms.Setup(gvk.ReplicaSet, metadata.ClusterWideInformerKey, &testutils.MockStore{Cache: map[string]any{
		"old":     newReplicaSet("old", &zero, 0),
		"current": newReplicaSet("current", &one, 1),
	}})
	ms.Setup(gvk.Job, metadata.ClusterWideInformerKey, &testutils.MockStore{Cache: map[string]any{
		"old-job":     newJob("old-job", 0, 2*time.Hour, 0),
		"running-job": newJob("running-job", 1, 0, 0),
	}})
	ms.Setup(gvk.Pod, metadata.ClusterWideInformerKey, &testutils.MockStore{Cache: map[string]any{
		"old-pod":     newPod("old-pod", corev1.PodSucceeded, 3*time.Hour, 2*time.Hour),
		"running-pod": newPod("running-pod", corev1.PodRunning, 3*time.Hour),
	}})
	set := receivertest.NewNopSettings(metadata.Type)
	rules := SkipRules{IdleReplicaSets: true, FinishedJobRetention: time.Hour, FinishedPodRetention: time.Hour}

	reported := func(dc *DataCollector) []string {
		m := dc.CollectMetricData(now)
		var names []string
		for i := 0; i < m.ResourceMetrics().Len(); i++ {
			attributes := m.ResourceMetrics().At(i).Resource().Attributes()
			for _, key := range []string{"k8s.replicaset.name", "k8s.job.name", "k8s.pod.name"} {
				if name, ok := attributes.Get(key); ok && name.Str() != "" {
					names = append(names, name.Str())
					break
				}
			}
		}
		return names
	}

	withRules := reported(NewDataCollector(set, ms, metadata.NewDefaultMetricsBuilderConfig(), nil, nil, WithSkipRules(rules)))
	require.NotEmpty(t, withRules)
	assert.ElementsMatch(t, []string{"current", "running-job", "running-pod"}, withRules)

	withoutRules := reported(NewDataCollector(set, ms, metadata.NewDefaultMetricsBuilderConfig(), nil, nil))
	assert.ElementsMatch(t, []string{"old", "current", "old-job", "running-job", "old-pod", "running-pod"}, withoutRules)
}
