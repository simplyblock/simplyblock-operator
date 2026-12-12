// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What csi-link puts on the two plugins, and what it must not put anywhere
// else.
//
// The pairs are the point: a plugin carrying the arguments and not the token
// has a link that cannot authenticate, and one carrying the token and not the
// arguments has a token nothing presents.

package driver

import (
	"slices"
	"strconv"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func volumeNamed(volumes []corev1.Volume, name string) *corev1.Volume {
	for i := range volumes {
		if volumes[i].Name == name {
			return &volumes[i]
		}
	}
	return nil
}

func mountNamed(mounts []corev1.VolumeMount, name string) *corev1.VolumeMount {
	for i := range mounts {
		if mounts[i].Name == name {
			return &mounts[i]
		}
	}
	return nil
}

func hasArg(c *corev1.Container, arg string) bool { return slices.Contains(c.Args, arg) }

func envNamed(c *corev1.Container, name string) *corev1.EnvVar {
	for i := range c.Env {
		if c.Env[i].Name == name {
			return &c.Env[i]
		}
	}
	return nil
}

// Both plugins dial, and both are addressed at the operator's Service in their
// own namespace. The node plugin serves storage on the link; the controller
// plugin links so the operator can see it.
func TestLinkReachesBothPlugins(t *testing.T) {
	d := testDriver("simplyblock")
	name := linkServiceName + ".simplyblock.svc"
	want := name + ":" + strconv.Itoa(linkPort)

	node := containerNamed(nodeDaemonSet(d, testImages).Spec.Template.Spec.Containers, "csi-node")
	controller := containerNamed(
		controllerStatefulSet(d, testImages).Spec.Template.Spec.Containers, controllerPluginName)

	for _, c := range []*corev1.Container{node, controller} {
		if !hasArg(c, "--link") {
			t.Errorf("%s does not carry --link", c.Name)
		}
		if got, _ := argValue(c, "--link-hub-address"); got != want {
			t.Errorf("%s dials %q, want %q", c.Name, got, want)
		}
		// The name verified against the certificate has no port: a SAN is a
		// name, and one with a port appended matches nothing.
		if got, _ := argValue(c, "--link-server-name"); got != name {
			t.Errorf("%s verifies %q, want %q", c.Name, got, name)
		}
	}
}

// The operator verifies the pod's claimed identity against its token and
// refuses a link that disagrees, so both halves come from the downward API.
func TestLinkedPluginsCarryTheirDownwardIdentity(t *testing.T) {
	d := testDriver("simplyblock")
	node := containerNamed(nodeDaemonSet(d, testImages).Spec.Template.Spec.Containers, "csi-node")

	for _, name := range []string{"POD_UID", "POD_NAME"} {
		e := envNamed(node, name)
		if e == nil {
			t.Fatalf("csi-node does not carry %s", name)
		}
		if e.ValueFrom == nil || e.ValueFrom.FieldRef == nil {
			t.Errorf("%s is not a downward-API reference, so a pod could claim to be another", name)
		}
	}
}

// A token bound to no audience is one anything holding it can replay against
// the operator, which is the whole reason the link authenticates.
func TestLinkTokenIsAudienceBound(t *testing.T) {
	d := testDriver("simplyblock")
	v := volumeNamed(nodeDaemonSet(d, testImages).Spec.Template.Spec.Volumes, linkTokenVolumeName)
	if v == nil || v.Projected == nil || len(v.Projected.Sources) == 0 {
		t.Fatal("the node plugin carries no projected token")
	}
	token := v.Projected.Sources[0].ServiceAccountToken
	if token == nil || token.Audience != linkAudience {
		t.Errorf("token audience = %+v, want %q", token, linkAudience)
	}
}

// linkedContainers are the three containers that dial the operator: both
// plugins and the metadata server's runner.
func linkedContainers(t *testing.T, d *simplyblockv1alpha2.SimplyblockDriver) []*corev1.Container {
	t.Helper()
	d = withMDS(d)
	_, sts := mdsObjects(t, d)
	return []*corev1.Container{
		containerNamed(nodeDaemonSet(d, testImages).Spec.Template.Spec.Containers, "csi-node"),
		containerNamed(controllerStatefulSet(d, testImages).Spec.Template.Spec.Containers, "csi-controller"),
		runnerContainer(t, sts),
	}
}

// With TLS on, every linked container verifies the operator with the CA bundle
// the TLS volume already mounts, and that volume is on the container, so the
// file the argument names is one the pod has.
func TestLinkVerifiesTheOperatorWithTheMountedCABundle(t *testing.T) {
	d := testDriver("simplyblock")
	d.Spec.TLS = simplyblockv1alpha2.DriverTLS{EnableTLS: ptr.To(true)}

	for _, c := range linkedContainers(t, d) {
		if got, _ := argValue(c, "--link-ca-file"); got != tlsMountPath+"/ca.crt" {
			t.Errorf("%s verifies the operator with %q, want %q", c.Name, got, tlsMountPath+"/ca.crt")
		}
		if m := mountNamed(c.VolumeMounts, tlsVolumeName); m == nil || m.MountPath != tlsMountPath {
			t.Errorf("%s names a CA bundle under %s without mounting it there", c.Name, tlsMountPath)
		}
		for _, flag := range []string{"--link-cert-file", "--link-key-file"} {
			if _, ok := argValue(c, flag); ok {
				t.Errorf("%s carries %s without mutual TLS", c.Name, flag)
			}
		}
	}
}

// Under mutual TLS every linked container also presents the client certificate
// the TLS volume carries for it.
func TestLinkPresentsTheClientCertificateUnderMutualTLS(t *testing.T) {
	d := testDriver("simplyblock")
	d.Spec.TLS = simplyblockv1alpha2.DriverTLS{EnableTLS: ptr.To(true), EnableMutualTLS: ptr.To(true)}

	for _, c := range linkedContainers(t, d) {
		for flag, want := range map[string]string{
			"--link-ca-file":   tlsMountPath + "/ca.crt",
			"--link-cert-file": tlsMountPath + "/tls.crt",
			"--link-key-file":  tlsMountPath + "/tls.key",
		} {
			if got, _ := argValue(c, flag); got != want {
				t.Errorf("%s: %s = %q, want %q", c.Name, flag, got, want)
			}
		}
	}
}

// With TLS off nothing is mounted to verify the operator with, and the
// containers dial plaintext, matching an operator that serves it.
func TestLinkDialsPlaintextWithTLSOff(t *testing.T) {
	for _, c := range linkedContainers(t, testDriver("simplyblock")) {
		for _, flag := range []string{"--link-ca-file", "--link-cert-file", "--link-key-file"} {
			if _, ok := argValue(c, flag); ok {
				t.Errorf("%s carries %s with TLS off", c.Name, flag)
			}
		}
	}
}

// The token reaches no sidecar: one holding it could open a link as this
// node.
func TestLinkVolumesReachOnlyThePluginContainers(t *testing.T) {
	d := testDriver("simplyblock")

	for _, pod := range []corev1.PodSpec{
		nodeDaemonSet(d, testImages).Spec.Template.Spec,
		controllerStatefulSet(d, testImages).Spec.Template.Spec,
	} {
		for _, c := range pod.Containers {
			plugin := c.Name == "csi-node" || c.Name == controllerPluginName
			for _, name := range []string{linkTokenVolumeName} {
				m := mountNamed(c.VolumeMounts, name)
				switch {
				case plugin && m == nil:
					t.Errorf("%s does not mount %s", c.Name, name)
				case plugin && !m.ReadOnly:
					t.Errorf("%s mounts %s writable", c.Name, name)
				case !plugin && m != nil:
					t.Errorf("sidecar %s mounts %s", c.Name, name)
				}
			}
		}
	}
}
