package v1alpha1

import (
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// MutableLatestTagWarning is emitted when a cluster's container image pins by the
// mutable `latest` tag (or leaves the tag empty, which the defaulting webhook
// resolves to `latest`).
const MutableLatestTagWarning = "container image uses the mutable 'latest' tag (set an explicit version tag, e.g. '26.3', or a digest) " +
	"so that pod restarts and scaling events cannot silently move the cluster to a different, untested version"

// warnMutableImageTags returns one warning per named image whose resolved tag is
// empty or `latest`.
//
// Defaulting to `latest` is deliberate (see the v1alpha2 defaults for the
// conversion rationale), so this warns instead of rejecting.
func warnMutableImageTags(images map[string]string) admission.Warnings {
	var warns admission.Warnings

	for name, tag := range images {
		if tag == "" || tag == "latest" {
			warns = append(warns, fmt.Sprintf("%s: %s", name, MutableLatestTagWarning))
		}
	}

	return warns
}
