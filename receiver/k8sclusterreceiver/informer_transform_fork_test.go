// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package k8sclusterreceiver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/receiver/receivertest"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/pdatatest/pmetrictest"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/clusterrole"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/clusterrolebinding"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/ingress"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/metadata"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/role"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/rolebinding"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/serviceaccount"
)

const lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// forkObjectMeta returns metadata as the API server sends it: managedFields, kubectl's
// last-applied-configuration and one other annotation and label. One of each keeps the
// emitted annotations and labels strings in a fixed order.
func forkObjectMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:            name,
		Namespace:       "default",
		UID:             types.UID("uid-" + name),
		ResourceVersion: "42",
		Labels:          map[string]string{"team": "platform"},
		Annotations: map[string]string{
			lastAppliedAnnotation: `{"apiVersion":"v1","kind":"Whole","metadata":{"name":"` + name + `"}}`,
			"owner":               "platform",
		},
		ManagedFields: []metav1.ManagedFieldsEntry{{
			Manager:    "kubectl-client-side-apply",
			Operation:  metav1.ManagedFieldsOperationUpdate,
			FieldsType: "FieldsV1",
			FieldsV1:   &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{}}`)},
		}},
	}
}

func withoutLastApplied(om metav1.ObjectMeta) metav1.ObjectMeta {
	stripped := *om.DeepCopy()
	delete(stripped.Annotations, lastAppliedAnnotation)
	return stripped
}

// The fork-only kinds are cached without managedFields and last-applied-configuration, and
// the transformed object emits the same metrics as the full object minus that annotation.
func TestTransformObjectForkKinds(t *testing.T) {
	automount := false
	policyRules := []rbacv1.PolicyRule{{Verbs: []string{"get", "list"}, APIGroups: []string{""}, Resources: []string{"pods"}}}
	subjects := []rbacv1.Subject{{Kind: "ServiceAccount", Name: "agent", Namespace: "default"}}
	roleRef := rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "view"}
	pathType := netv1.PathTypePrefix

	tests := []struct {
		name string
		// object returns the object with the given metadata, every other field set.
		object func(om metav1.ObjectMeta) any
		record func(mb *metadata.MetricsBuilder, object any, ts pcommon.Timestamp)
	}{
		{
			name: "role",
			object: func(om metav1.ObjectMeta) any {
				return &rbacv1.Role{ObjectMeta: om, Rules: policyRules}
			},
			record: func(mb *metadata.MetricsBuilder, object any, ts pcommon.Timestamp) {
				role.RecordMetrics(mb, object.(*rbacv1.Role), ts)
			},
		},
		{
			name: "clusterrole",
			object: func(om metav1.ObjectMeta) any {
				return &rbacv1.ClusterRole{
					ObjectMeta:      om,
					Rules:           policyRules,
					AggregationRule: &rbacv1.AggregationRule{ClusterRoleSelectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"aggregate": "true"}}}},
				}
			},
			record: func(mb *metadata.MetricsBuilder, object any, ts pcommon.Timestamp) {
				clusterrole.RecordMetrics(mb, object.(*rbacv1.ClusterRole), ts)
			},
		},
		{
			name: "rolebinding",
			object: func(om metav1.ObjectMeta) any {
				return &rbacv1.RoleBinding{ObjectMeta: om, Subjects: subjects, RoleRef: roleRef}
			},
			record: func(mb *metadata.MetricsBuilder, object any, ts pcommon.Timestamp) {
				rolebinding.RecordMetrics(mb, object.(*rbacv1.RoleBinding), ts)
			},
		},
		{
			name: "clusterrolebinding",
			object: func(om metav1.ObjectMeta) any {
				return &rbacv1.ClusterRoleBinding{ObjectMeta: om, Subjects: subjects, RoleRef: roleRef}
			},
			record: func(mb *metadata.MetricsBuilder, object any, ts pcommon.Timestamp) {
				clusterrolebinding.RecordMetrics(mb, object.(*rbacv1.ClusterRoleBinding), ts)
			},
		},
		{
			name: "serviceaccount",
			object: func(om metav1.ObjectMeta) any {
				return &corev1.ServiceAccount{
					ObjectMeta:                   om,
					Secrets:                      []corev1.ObjectReference{{Name: "agent-token", Namespace: "default"}},
					ImagePullSecrets:             []corev1.LocalObjectReference{{Name: "registry"}},
					AutomountServiceAccountToken: &automount,
				}
			},
			record: func(mb *metadata.MetricsBuilder, object any, ts pcommon.Timestamp) {
				serviceaccount.RecordMetrics(mb, object.(*corev1.ServiceAccount), ts)
			},
		},
		{
			name: "ingress",
			object: func(om metav1.ObjectMeta) any {
				className := "nginx"
				return &netv1.Ingress{
					ObjectMeta: om,
					Spec: netv1.IngressSpec{
						IngressClassName: &className,
						Rules: []netv1.IngressRule{{
							Host: "app.example.com",
							IngressRuleValue: netv1.IngressRuleValue{HTTP: &netv1.HTTPIngressRuleValue{Paths: []netv1.HTTPIngressPath{{
								Path:     "/",
								PathType: &pathType,
								Backend:  netv1.IngressBackend{Service: &netv1.IngressServiceBackend{Name: "app", Port: netv1.ServiceBackendPort{Number: 80}}},
							}}}},
						}},
					},
					Status: netv1.IngressStatus{LoadBalancer: netv1.IngressLoadBalancerStatus{Ingress: []netv1.IngressLoadBalancerIngress{{IP: "10.0.0.1"}}}},
				}
			},
			record: func(mb *metadata.MetricsBuilder, object any, ts pcommon.Timestamp) {
				ingress.RecordMetrics(mb, object.(*netv1.Ingress), ts)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			om := forkObjectMeta(tt.name)
			original := tt.object(om)

			transformed, err := transformObject(original)
			require.NoError(t, err)
			require.NotSame(t, original, transformed, "the kind must have a transform")

			transformedMeta := transformed.(metav1.Object)
			assert.Empty(t, transformedMeta.GetManagedFields())
			assert.NotContains(t, transformedMeta.GetAnnotations(), lastAppliedAnnotation)
			assert.Equal(t, map[string]string{"owner": "platform"}, transformedMeta.GetAnnotations())

			ts := pcommon.NewTimestampFromTime(om.CreationTimestamp.Time)
			mb := metadata.NewMetricsBuilder(metadata.NewDefaultMetricsBuilderConfig(), receivertest.NewNopSettings(metadata.Type))
			tt.record(mb, tt.object(withoutLastApplied(om)), ts)
			want := mb.Emit()
			tt.record(mb, transformed, ts)
			got := mb.Emit()

			require.Positive(t, want.DataPointCount())
			assert.NoError(t, pmetrictest.CompareMetrics(want, got))
		})
	}
}
