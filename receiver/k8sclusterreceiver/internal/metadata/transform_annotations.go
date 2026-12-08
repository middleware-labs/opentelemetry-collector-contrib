// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package metadata // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/k8sclusterreceiver/internal/metadata"

import (
	"strings"

	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// lastAppliedConfigAnnotation is set by `kubectl apply` and holds a JSON copy of the whole object.
const lastAppliedConfigAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// TransformObjectMetaWithAnnotations is TransformObjectMeta for kinds whose annotations are
// emitted as a resource attribute. It keeps the annotations except kubectl's
// last-applied-configuration, which would add a second copy of the object to the cache and to
// every data point.
func TransformObjectMetaWithAnnotations(om v1.ObjectMeta) v1.ObjectMeta {
	newOM := TransformObjectMeta(om)
	if len(om.Annotations) == 0 {
		return newOM
	}
	newOM.Annotations = make(map[string]string, len(om.Annotations))
	for key, value := range om.Annotations {
		if !strings.HasPrefix(key, lastAppliedConfigAnnotation) {
			newOM.Annotations[key] = value
		}
	}
	return newOM
}
