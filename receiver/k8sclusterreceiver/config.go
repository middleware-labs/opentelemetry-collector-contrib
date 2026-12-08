// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package k8sclusterreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver"

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/collector/component"

	"github.com/open-telemetry/opentelemetry-collector-contrib/internal/k8sconfig"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/metadata"
)

// Config defines configuration for kubernetes cluster receiver.
type Config struct {
	APIConfig k8sconfig.APIConfig `mapstructure:",squash"`

	// Collection interval for metrics.
	CollectionInterval time.Duration `mapstructure:"collection_interval"`

	// Node condition types to report. See all condition types, see
	// here: https://kubernetes.io/docs/concepts/architecture/nodes/#condition.
	NodeConditionTypesToReport []string `mapstructure:"node_conditions_to_report"`
	// Allocate resource types to report. See all resource types, see
	// here: https://kubernetes.io/docs/tasks/administer-cluster/reserve-compute-resources/#node-allocatable
	AllocatableTypesToReport []string `mapstructure:"allocatable_types_to_report"`
	// List of exporters to which metadata from this receiver should be forwarded to.
	MetadataExporters []string `mapstructure:"metadata_exporters"`

	// Whether OpenShift support should be enabled or not.
	Distribution string `mapstructure:"distribution"`

	// Collection interval for metadata.
	// Metadata of the particular entity in the cluster is collected when the entity changes.
	// In addition metadata of all entities is collected periodically even if no changes happen.
	// Setting the duration to 0 will disable periodic collection (however will not impact
	// metadata collection on changes).
	MetadataCollectionInterval time.Duration `mapstructure:"metadata_collection_interval"`

	// MetricsBuilderConfig allows customizing scraped metrics/attributes representation.
	MetricsBuilderConfig metadata.MetricsBuilderConfig `mapstructure:",squash"`

	// Deprecated: This field is no longer supported, use cfg.Namespaces instead.
	Namespace string `mapstructure:"namespace"`

	// Namespaces to fetch resources from. If this is set, certain cluster-wide resources such as Nodes or Namespaces
	// will not be able to be observed. Setting this option is recommended in environments where due to security restrictions
	// the collector cannot be granted cluster-wide permissions.
	Namespaces []string `mapstructure:"namespaces"`

	// K8sLeaderElector defines the reference to the k8s leader elector extension
	// use this when k8s cluster receiver needs to be deployed in HA mode
	K8sLeaderElector *component.ID `mapstructure:"k8s_leader_elector"`

	// DisabledKinds lists Kubernetes kinds (for example ClusterRole or ReplicaSet, case-insensitive)
	// that are neither watched nor reported. Use it for kinds the collector is not allowed to
	// list: a watch that cannot list never syncs, and the receiver stops after the initial sync
	// timeout. Pod, Node and Namespace cannot be disabled.
	DisabledKinds []string `mapstructure:"disabled_kinds"`

	// SkipIdleReplicaSets stops reporting a ReplicaSet while it has 0 desired and 0 current
	// replicas, such as the old revisions a Deployment keeps after each rollout.
	SkipIdleReplicaSets bool `mapstructure:"skip_idle_replicasets"`

	// FinishedJobRetention stops reporting a Job this long after it succeeded or failed.
	// 0 keeps reporting finished Jobs until they are deleted.
	FinishedJobRetention time.Duration `mapstructure:"finished_job_retention"`

	// FinishedPodRetention stops reporting a pod and its containers this long after the pod
	// succeeded or failed. 0 keeps reporting finished pods until they are deleted.
	FinishedPodRetention time.Duration `mapstructure:"finished_pod_retention"`
}

// requiredKinds are always watched: the receiver's core metrics come from them.
var requiredKinds = []string{"Pod", "Node", "Namespace"}

// disableableKinds are the kinds DisabledKinds accepts.
var disableableKinds = []string{
	"ClusterResourceQuota", "ClusterRole", "ClusterRoleBinding", "CronJob", "DaemonSet",
	"Deployment", "EndpointSlice", "HorizontalPodAutoscaler", "Ingress", "Job",
	"PersistentVolume", "PersistentVolumeClaim", "ReplicaSet", "ReplicationController",
	"ResourceQuota", "Role", "RoleBinding", "Service", "ServiceAccount", "StatefulSet",
}

// isKindDisabled reports whether kind is listed in DisabledKinds.
func (cfg *Config) isKindDisabled(kind string) bool {
	return slices.ContainsFunc(cfg.DisabledKinds, func(disabled string) bool {
		return strings.EqualFold(disabled, kind)
	})
}

func (cfg *Config) Validate() error {
	switch cfg.Distribution {
	case distributionOpenShift:
	case distributionKubernetes:
	default:
		return fmt.Errorf("\"%s\" is not a supported distribution. Must be one of: \"openshift\", \"kubernetes\"", cfg.Distribution)
	}

	var errs []error
	for _, kind := range cfg.DisabledKinds {
		switch {
		case slices.ContainsFunc(requiredKinds, func(required string) bool { return strings.EqualFold(required, kind) }):
			errs = append(errs, fmt.Errorf("disabled_kinds: %q cannot be disabled", kind))
		case !slices.ContainsFunc(disableableKinds, func(known string) bool { return strings.EqualFold(known, kind) }):
			errs = append(errs, fmt.Errorf("disabled_kinds: %q is not a supported kind. Must be one of: %s", kind, strings.Join(disableableKinds, ", ")))
		}
	}
	if cfg.FinishedJobRetention < 0 {
		errs = append(errs, errors.New("finished_job_retention must not be negative"))
	}
	if cfg.FinishedPodRetention < 0 {
		errs = append(errs, errors.New("finished_pod_retention must not be negative"))
	}
	return errors.Join(errs...)
}
