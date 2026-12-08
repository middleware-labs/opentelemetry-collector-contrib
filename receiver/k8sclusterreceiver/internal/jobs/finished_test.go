// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package jobs

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A failed Job keeps only its Failed condition in the cache, so FinishedAt still works on the
// transformed object.
func TestTransformKeepsFailedCondition(t *testing.T) {
	failedAt := metav1.NewTime(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
	job := &batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
		{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, LastTransitionTime: failedAt, Message: "BackoffLimitExceeded"},
		{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: failedAt, Reason: "BackoffLimitExceeded", Message: "Job has reached the specified backoff limit"},
	}}}

	transformed := Transform(job)

	assert.Equal(t, []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: failedAt}}, transformed.Status.Conditions)
	assert.Equal(t, &failedAt, FinishedAt(transformed))
}

func TestFinishedAt(t *testing.T) {
	completedAt := metav1.NewTime(time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC))

	assert.Equal(t, &completedAt, FinishedAt(&batchv1.Job{Status: batchv1.JobStatus{CompletionTime: &completedAt}}))
	assert.Nil(t, FinishedAt(&batchv1.Job{Status: batchv1.JobStatus{Active: 1}}), "a running Job has not finished")
	assert.Nil(t, FinishedAt(&batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
		{Type: batchv1.JobFailed, Status: corev1.ConditionFalse},
	}}}), "a Failed condition that is not true does not finish the Job")
}
