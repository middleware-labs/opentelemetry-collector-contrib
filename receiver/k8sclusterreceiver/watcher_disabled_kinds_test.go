// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package k8sclusterreceiver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/gvk"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/metadata"
)

// newFakeClientWithForkResources serves every kind the receiver watches, the fork-only RBAC,
// ServiceAccount and Ingress kinds included.
func newFakeClientWithForkResources() *fake.Clientset {
	client := newFakeClientWithAllResources()
	for _, resources := range client.Resources {
		if resources.GroupVersion == "v1" {
			resources.APIResources = append(resources.APIResources, gvkToAPIResource(gvk.ServiceAccount))
		}
	}
	client.Resources = append(client.Resources,
		&metav1.APIResourceList{
			GroupVersion: "rbac.authorization.k8s.io/v1",
			APIResources: []metav1.APIResource{
				gvkToAPIResource(gvk.Role),
				gvkToAPIResource(gvk.RoleBinding),
				gvkToAPIResource(gvk.ClusterRole),
				gvkToAPIResource(gvk.ClusterRoleBinding),
			},
		},
		&metav1.APIResourceList{
			GroupVersion: "networking.k8s.io/v1",
			APIResources: []metav1.APIResource{gvkToAPIResource(gvk.Ingress)},
		},
	)
	return client
}

func TestDisabledKindsAreNotWatched(t *testing.T) {
	cfg := &Config{
		MetricsBuilderConfig: metadata.NewDefaultMetricsBuilderConfig(),
		DisabledKinds:        []string{"ClusterRole", "clusterrolebinding", "REPLICASET"},
	}
	rw := &resourceWatcher{
		client:        newFakeClientWithForkResources(),
		logger:        zap.NewNop(),
		metadataStore: metadata.NewStore(),
		config:        cfg,
	}

	require.NoError(t, rw.prepareSharedInformerFactory())

	for _, kind := range []schema.GroupVersionKind{gvk.ClusterRole, gvk.ClusterRoleBinding, gvk.ReplicaSet} {
		assert.Empty(t, rw.metadataStore.Get(kind), "%s is disabled and must not be watched", kind.Kind)
	}
	for _, kind := range []schema.GroupVersionKind{gvk.Pod, gvk.Node, gvk.Namespace, gvk.Role, gvk.RoleBinding, gvk.ServiceAccount, gvk.Ingress, gvk.Deployment, gvk.Job} {
		assert.NotEmpty(t, rw.metadataStore.Get(kind), "%s is not disabled and must be watched", kind.Kind)
	}
}

func TestNoKindsDisabledByDefault(t *testing.T) {
	rw := &resourceWatcher{
		client:        newFakeClientWithForkResources(),
		logger:        zap.NewNop(),
		metadataStore: metadata.NewStore(),
		config:        &Config{MetricsBuilderConfig: metadata.NewDefaultMetricsBuilderConfig()},
	}

	require.NoError(t, rw.prepareSharedInformerFactory())

	for _, kind := range []schema.GroupVersionKind{gvk.ClusterRole, gvk.ClusterRoleBinding, gvk.ReplicaSet, gvk.Role, gvk.Ingress} {
		assert.NotEmpty(t, rw.metadataStore.Get(kind), "%s must be watched", kind.Kind)
	}
}
