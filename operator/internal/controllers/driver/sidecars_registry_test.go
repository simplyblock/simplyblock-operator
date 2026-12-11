// Checks that every default sidecar image in sidecars.go exists in its
// registry, so a default that names an image nobody pushed fails here rather
// than as an ImagePullBackOff on a cluster.
//
// The check reaches quay.io, so it runs only with SB_CHECK_REGISTRY=1
// (`make -C operator check-sidecar-images`) and is skipped in the offline unit
// suite. It sits beside the other sidecar tests because it reads the same
// constants they do.

package driver

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// registryCheckEnv turns the registry check on.
const registryCheckEnv = "SB_CHECK_REGISTRY"

// manifestAccept is every manifest media type a sidecar image is published
// as: a multi-architecture index or list, or a single manifest.
var manifestAccept = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

// Every image the operator runs as a sidecar when the deployment overrides
// nothing is pullable anonymously. A missing one leaves the controller plugin
// without that sidecar on every cluster that turns its feature on.
func TestEveryDefaultSidecarImageIsPullable(t *testing.T) {
	if os.Getenv(registryCheckEnv) != "1" {
		t.Skipf("reaches the image registries; set %s=1 to run it", registryCheckEnv)
	}
	s := sidecars(testDriver("simplyblock"))
	images := map[string]string{
		"provisioner":         s.provisioner,
		"attacher":            s.attacher,
		"resizer":             s.resizer,
		"snapshotter":         s.snapshotter,
		"snapshotterV1beta2":  snapshotterImageV1beta2,
		"snapshotterV1":       snapshotterImageV1,
		"healthMonitor":       s.healthMonitor,
		"nodeDriverRegistrar": s.nodeDriverRegistrar,
		"csiAddons":           s.csiAddons,
		"snapshotMetadata":    s.snapshotMetadata,
	}
	client := &http.Client{Timeout: 30 * time.Second}
	for name, image := range images {
		t.Run(name, func(t *testing.T) {
			url, ok := manifestURL(image)
			if !ok {
				t.Fatalf("%s default %q is not registry/repository:tag", name, image)
			}
			req, err := http.NewRequestWithContext(context.Background(), http.MethodHead, url, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept", manifestAccept)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("%s default %q: %v", name, image, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("%s default %q is not pullable: HEAD %s answered %s",
					name, image, url, resp.Status)
			}
		})
	}
}

// manifestURL is the registry API address of a tagged image's manifest.
func manifestURL(image string) (string, bool) {
	registry, rest, ok := strings.Cut(image, "/")
	if !ok {
		return "", false
	}
	repository, tag, ok := strings.Cut(rest, ":")
	if !ok || tag == "" {
		return "", false
	}
	return "https://" + registry + "/v2/" + repository + "/manifests/" + tag, true
}
