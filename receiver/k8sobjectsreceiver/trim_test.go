// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package k8sobjectsreceiver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func objectWithBookkeeping() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "ReplicaSet",
		"metadata": map[string]any{
			"name": "web-5d8f",
			"annotations": map[string]any{
				lastAppliedConfigAnnotation:         `{"spec":{"env":[{"name":"TOKEN","value":"s3cr3t"}]}}`,
				"deployment.kubernetes.io/revision": "3",
			},
			"managedFields": []any{map[string]any{"manager": "kube-controller-manager"}},
		},
		"spec": map[string]any{"replicas": int64(2)},
	}}
}

func TestTrimObject(t *testing.T) {
	kr := &k8sobjectsreceiver{config: &Config{DropManagedFields: true, RedactLastAppliedConfiguration: true}}
	obj := objectWithBookkeeping()

	kr.trimObject(obj)

	_, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "metadata", "managedFields")
	assert.False(t, found, "managedFields are dropped")
	annotations := obj.GetAnnotations()
	assert.Equal(t, "-", annotations[lastAppliedConfigAnnotation], "the value is redacted, the key is kept")
	assert.Equal(t, "3", annotations["deployment.kubernetes.io/revision"], "other annotations are untouched")
	assert.Equal(t, "web-5d8f", obj.GetName())
}

func TestTrimObjectDisabled(t *testing.T) {
	kr := &k8sobjectsreceiver{config: &Config{}}
	obj := objectWithBookkeeping()

	kr.trimObject(obj)

	assert.Equal(t, objectWithBookkeeping(), obj)
}

func TestTrimObjectWithoutAnnotations(t *testing.T) {
	kr := &k8sobjectsreceiver{config: &Config{DropManagedFields: true, RedactLastAppliedConfiguration: true}}
	obj := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "a"}}}

	kr.trimObject(obj)

	assert.Equal(t, map[string]any{"metadata": map[string]any{"name": "a"}}, obj.Object)
}
