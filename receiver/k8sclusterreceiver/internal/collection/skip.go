// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package collection // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/collection"

import (
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/jobs"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/pod"
)

// SkipRules selects idle and finished objects that are not reported. The zero value reports
// everything.
type SkipRules struct {
	// IdleReplicaSets skips a ReplicaSet with 0 desired and 0 current replicas.
	IdleReplicaSets bool
	// FinishedJobRetention skips a Job this long after it finished. 0 never skips.
	FinishedJobRetention time.Duration
	// FinishedPodRetention skips a pod this long after it finished. 0 never skips.
	FinishedPodRetention time.Duration
}

// Option configures a DataCollector.
type Option func(*DataCollector)

// WithSkipRules sets the idle and finished objects the DataCollector does not report.
func WithSkipRules(rules SkipRules) Option {
	return func(dc *DataCollector) {
		dc.skipRules = rules
	}
}

// skipReplicaSet reports whether rs is an idle ReplicaSet, such as an old Deployment revision.
// Status.Replicas does not count terminating pods.
func (rules SkipRules) skipReplicaSet(rs *appsv1.ReplicaSet) bool {
	return rules.IdleReplicaSets &&
		rs.Spec.Replicas != nil && *rs.Spec.Replicas == 0 &&
		rs.Status.Replicas == 0
}

// skipJob reports whether job finished longer than the retention ago.
func (rules SkipRules) skipJob(job *batchv1.Job, now time.Time) bool {
	return job.Status.Active == 0 && finishedLongerThan(jobs.FinishedAt(job), rules.FinishedJobRetention, now)
}

// skipPod reports whether p finished longer than the retention ago.
func (rules SkipRules) skipPod(p *corev1.Pod, now time.Time) bool {
	return finishedLongerThan(pod.FinishedAt(p), rules.FinishedPodRetention, now)
}

func finishedLongerThan(finishedAt *metav1.Time, retention time.Duration, now time.Time) bool {
	return retention > 0 && finishedAt != nil && now.Sub(finishedAt.Time) > retention
}
