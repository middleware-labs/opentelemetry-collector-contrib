// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package metadata

import (
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTransformObjectMetaWithAnnotations(t *testing.T) {
	om := v1.ObjectMeta{
		Name:   "my-role",
		UID:    "my-role-uid",
		Labels: map[string]string{"team": "platform"},
		Annotations: map[string]string{
			"kubectl.kubernetes.io/last-applied-configuration": `{"apiVersion":"rbac.authorization.k8s.io/v1"}`,
			"owner": "platform",
		},
		ManagedFields: []v1.ManagedFieldsEntry{{Manager: "kubectl", Operation: v1.ManagedFieldsOperationApply}},
	}

	got := TransformObjectMetaWithAnnotations(om)

	assert.Equal(t, v1.ObjectMeta{
		Name:        "my-role",
		UID:         "my-role-uid",
		Labels:      map[string]string{"team": "platform"},
		Annotations: map[string]string{"owner": "platform"},
	}, got)
}

func TestTransformObjectMetaWithAnnotationsWithoutAnnotations(t *testing.T) {
	got := TransformObjectMetaWithAnnotations(v1.ObjectMeta{Name: "my-role"})

	assert.Nil(t, got.Annotations)
}
