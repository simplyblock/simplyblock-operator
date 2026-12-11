// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A development build's defaults (design-image-list.md §4.2): an operator
// running the unsealed base file takes an entry's development reference, on
// registry.simplyblock.ai, where the entry's own image applies, and a sealed
// file never does.

package images

import (
	"strings"
	"testing"
)

const developmentUltra = "registry.simplyblock.ai/ultra:main-latest"

// developmentList is a base file whose ultra names a development reference.
var developmentList = `version: 1
images:
  ultra:
    image: quay.io/simplyblock-io/ultra:${version}
    development: ` + developmentUltra + `
    rollout: Upgrade
    scope: StorageCluster
  prometheus:
    image: quay.io/simplyblock-io/prometheus:v2.51.0
`

func TestADevelopmentBuildTakesTheDevelopmentReference(t *testing.T) {
	r := newResolver(t, Config{ListPath: writeList(t, developmentList),
		OperatorImage: "registry.simplyblock.ai/simplyblock/simplyblock-operator:feat-x"})
	res := resolve(t, r, "ultra")
	if res.Image != developmentUltra || res.From != SourceDevelopment {
		t.Errorf("ultra = %s from %s, want %s from %s", res.Image, res.From, developmentUltra, SourceDevelopment)
	}
	// An entry without one keeps its pinned upstream image.
	if res := resolve(t, r, "prometheus"); res.Image != "quay.io/simplyblock-io/prometheus:v2.51.0" {
		t.Errorf("prometheus = %s, want its own image", res.Image)
	}
}

func TestASealedFileNeverTakesTheDevelopmentReference(t *testing.T) {
	sealed := strings.Replace(developmentList, "version: 1", "version: 1\nrelease: v26.4.0", 1)
	sealed = strings.Replace(sealed, "${version}", "26.4.0", 1)
	r := newResolver(t, Config{ListPath: writeList(t, sealed)})
	if res := resolve(t, r, "ultra"); res.Image != "quay.io/simplyblock-io/ultra:26.4.0" || res.From != SourceDefault {
		t.Errorf("ultra = %s from %s, want the release's image", res.Image, res.From)
	}
}

// An override still decides above the development reference.
func TestAnOverrideBeatsTheDevelopmentReference(t *testing.T) {
	r := newResolver(t, Config{ListPath: writeList(t, developmentList),
		EnvOverrides: map[Name]string{"ultra": "registry.simplyblock.ai/ultra:feat-y-latest"}})
	if res := resolve(t, r, "ultra"); res.Image != "registry.simplyblock.ai/ultra:feat-y-latest" {
		t.Errorf("ultra = %s, want the override", res.Image)
	}
}

func TestADevelopmentReferenceOutsideTheInternalRegistryIsRefused(t *testing.T) {
	refused(t, strings.Replace(developmentList, developmentUltra, "quay.io/simplyblock-io/ultra:main", 1),
		"ultra", "development", "registry.simplyblock.ai")
	refused(t, strings.Replace(developmentList, developmentUltra, "registry.simplyblock.ai/ultra:${version}", 1),
		"ultra", "development", "placeholder")
}

// A declared channel states where its images come from, so the development
// reference never replaces an entry the channel's repositories move.
func TestADeclaredChannelKeepsItsRepositoryInADevelopmentBuild(t *testing.T) {
	list := strings.Replace(developmentList, "version: 1", "version: 1"+certifiedChannel, 1)
	list = strings.Replace(list, "    scope: StorageCluster\n",
		"    scope: StorageCluster\n    repositories:\n      OpenShiftCertified: registry.connect.redhat.com/simplyblock/storage-plane\n", 1)
	list += "    repositories:\n      OpenShiftCertified: registry.connect.redhat.com/simplyblock/prometheus\n"
	r := newResolver(t, Config{ListPath: writeList(t, list), Channel: "OpenShiftCertified",
		Distribution: "OpenShift", OperatorImage: "registry.simplyblock.ai/simplyblock/simplyblock-operator:feat-x"})
	if res := resolve(t, r, "ultra"); !strings.HasPrefix(res.Image, "registry.connect.redhat.com/") {
		t.Errorf("ultra = %s, want the channel's repository", res.Image)
	}
}
