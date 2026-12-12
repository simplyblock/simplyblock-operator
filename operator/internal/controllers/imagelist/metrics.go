// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The image metrics of design-image-list.md §12 that the image list reconciler
// sets from what it records: one series per image in use, and the number of
// overrides currently ignored. simplyblock_images_sealed_state is the
// resolver's, set at startup.

package imagelist

import (
	"maps"
	"slices"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/simplyblock/simplyblock-operator/internal/images"
)

var (
	// imagesInfo is simplyblock_images_info.
	imagesInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "simplyblock_images_info",
		Help: "One series per image in use, naming the image and where it came from.",
	}, []string{"name", "cluster", "object", "image", "from"})

	// overridesIgnored is simplyblock_images_overrides_ignored_count.
	overridesIgnored = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "simplyblock_images_overrides_ignored_count",
		Help: "The number of image overrides currently ignored.",
	})
)

func init() {
	metrics.Registry.MustRegister(imagesInfo, overridesIgnored)
}

// recordMetrics replaces every series of simplyblock_images_info with the
// images all records.
func recordMetrics(all images.Resolutions) {
	imagesInfo.Reset()
	set := func(entries map[images.Name]images.Resolution, cluster, object string) {
		for _, name := range slices.Sorted(maps.Keys(entries)) {
			res := entries[name]
			imagesInfo.WithLabelValues(string(name), cluster, object, res.Image, string(res.From)).Set(1)
		}
	}
	set(all.Images, "", "")
	for _, cluster := range slices.Sorted(maps.Keys(all.Clusters)) {
		set(all.Clusters[cluster], cluster, "")
	}
	for _, object := range slices.Sorted(maps.Keys(all.Objects)) {
		set(all.Objects[object], "", object)
	}
}
