// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What the operator reports about the image list it read (design-image-list.md
// §11, §12): whether it is sealed, and whether a release build runs without the
// sealed file, which pulls every image named by tag by its tag.

package images

import (
	"regexp"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// sealedGauge is simplyblock_images_sealed_state.
var sealedGauge = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "simplyblock_images_sealed_state",
	Help: "1 when the operator reads a sealed image list, 0 when it reads the base file.",
})

func init() {
	metrics.Registry.MustRegister(sealedGauge)
}

// RecordSealed sets simplyblock_images_sealed_state from the list r read.
func RecordSealed(r *Resolver) {
	if r.Sealed() {
		sealedGauge.Set(1)
		return
	}
	sealedGauge.Set(0)
}

// releaseTag matches the tags the release workflow pushes the operator under,
// such as v26.4.0, v26.4.0-1, and v26.4.0-beta7. Development builds are tagged
// with a branch name, main, or pr.<number>.
var releaseTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z.-]+)?$`)

// IsReleaseTag reports whether tag is one the release workflow pushes.
func IsReleaseTag(tag string) bool { return releaseTag.MatchString(tag) }

// UnsealedRelease reports whether a release build of the operator reads the
// base file rather than the sealed one. Its images named by tag are then
// pulled by tag, which an air-gapped node mirroring by digest cannot serve.
func (r *Resolver) UnsealedRelease() bool {
	if r.Sealed() {
		return false
	}
	op, err := ParseReference(r.operatorImage)
	return err == nil && IsReleaseTag(op.Tag)
}
