// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The control-plane storage driver, controlplane-storage.csi.simplyblock.io:
// the CSI driver that serves the simplyblock control plane's own volumes from
// the node's root filesystem (design-controlplane-storage.md §5). It ships in
// the spdkcsi image as /app/controlplane-storage, a binary of its own so that
// neither driver's flags or logs can be mistaken for the other's.
//
// One process serves the identity, controller, and node services on one
// socket. Every node runs it beside its own external-provisioner in
// distributed mode, so there is no central controller.

package main

import (
	"context"
	"flag"
	"os"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog"
	"k8s.io/mount-utils"

	"github.com/simplyblock/atlas/blockdev"
	"github.com/simplyblock/atlas/loopdev"
	"github.com/simplyblock/atlas/luks"

	"github.com/simplyblock/csi-driver/internal/controlplanestorage"
	"github.com/simplyblock/csi-driver/internal/controlplanestorage/kmipstore"
	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
	"github.com/simplyblock/csi-driver/internal/recoverykey"
)

// version is set at build time through the linker flag -X main.version.
var version = "dev"

func main() {
	cfg := controlplanestorage.Config{Version: version}
	endpoint := flag.String("endpoint", "unix:///csi/csi.sock", "CSI endpoint")
	flag.StringVar(&cfg.NodeID, "node-id", "", "This node's name, its topology value and identity")
	flag.StringVar(&cfg.Root, "root", "/var/lib/simplyblock/controlplane-storage",
		"Where volumes live, the same path inside the container and on the host")
	flag.StringVar(&cfg.AllowedNamespace, "allowed-namespace", "",
		"The only namespace whose claims CreateVolume accepts")
	flag.IntVar(&cfg.ReservePercent, "reserve-percent", 15,
		"Share of the filesystem holding --root that volumes never take, in percent")
	flag.StringVar(&cfg.KeyStore, "key-store", "",
		"The key store new volumes are encrypted with: Secret, or empty for no encryption")
	kekSecret := flag.String("kek-secret", "simplyblock-controlplane-storage-kek",
		"The Secret in --allowed-namespace holding the key-encryption keys")
	recoveryKey := flag.String("recovery-key", "",
		"The public recovery key, in base64, every volume key is also sealed under, or empty")
	recoverySecret := flag.String("recovery-secret", "simplyblock-controlplane-storage-recovery",
		"The Secret in --allowed-namespace a recovery puts the private recovery key in")
	kmipEndpoint := flag.String("kmip-endpoint", "",
		"The KMIP server, host:port, that runs the KMIP key store, or empty")
	kmipKeyName := flag.String("kmip-key-name", "simplyblock-controlplane-storage",
		"The KMIP Name of the key-encryption key on the KMIP server")
	kmipCredentials := flag.String("kmip-credentials", "/etc/simplyblock/kmip",
		"The directory holding the KMIP client certificate as tls.crt and tls.key, and the server's CA as ca.crt")
	kmipKeyExchange := flag.String("kmip-key-exchange", string(kmipstore.PostQuantumPreferred),
		"PostQuantumPreferred, or PostQuantumRequired to refuse a classical TLS key exchange with the KMIP server")

	klog.InitFlags(nil)
	if err := flag.Set("logtostderr", "true"); err != nil {
		klog.Exitf("set logtostderr: %v", err)
	}
	flag.Parse()

	// The Secret store always runs, so volumes it wrapped stage whatever
	// --key-store says now (design §4.6).
	running := []string{controlplanestorage.SecretKeyStoreName}
	if *kmipEndpoint != "" {
		running = append(running, kmipstore.Name)
	}
	if err := cfg.Validate(); err != nil {
		klog.Errorf("invalid configuration: %v", err)
		os.Exit(2)
	}
	if err := cfg.ValidateKeyStore(running...); err != nil {
		klog.Errorf("invalid configuration: %v", err)
		os.Exit(2)
	}
	var recoveryPublic *recoverykey.PublicKey
	if *recoveryKey != "" {
		var err error
		if recoveryPublic, err = recoverykey.Parse(*recoveryKey); err != nil {
			klog.Errorf("invalid --recovery-key: %v", err)
			os.Exit(2)
		}
	}
	if err := controlplanestorage.PrepareRoot(cfg.Root); err != nil {
		klog.Exitf("prepare %s: %v", cfg.Root, err)
	}

	deps := controlplanestorage.Deps{
		FS:       controlplanestorage.HostFS{},
		Run:      blockdev.Exec,
		Loops:    controlplanestorage.HostLoops(loopdev.New()),
		Mounter:  mount.New(""),
		Crypt:    luks.New(),
		Recovery: recoveryPublic,
	}
	var events func(eventType string) func(reason, message string)
	kube, err := kubeClient()
	if err != nil {
		// The volumes are served without the API server. Only the sweep of
		// volumes no PV describes needs it (design §5.8).
		klog.Errorf("no Kubernetes client, so volumes no PV describes are not swept: %v", err)
	} else {
		deps.PersistentVolumes = func(ctx context.Context) ([]corev1.PersistentVolume, error) {
			list, err := kube.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
			if err != nil {
				return nil, err
			}
			return list.Items, nil
		}
		deps.PersistentVolumeClaims = func(ctx context.Context) ([]corev1.PersistentVolumeClaim, error) {
			list, err := kube.CoreV1().PersistentVolumeClaims("").List(ctx, metav1.ListOptions{})
			if err != nil {
				return nil, err
			}
			return list.Items, nil
		}
		events = nodeEvents(kube, cfg.NodeID)
		deps.Event = events(corev1.EventTypeNormal)
		// The store runs whatever --key-store says, so a volume encrypted
		// before encryption was turned off still stages (design §4.6).
		secrets := kube.CoreV1().Secrets(cfg.AllowedNamespace)
		deps.KeyStores = []controlplanestorage.KeyStore{controlplanestorage.NewSecretKeyStore(
			func(ctx context.Context) (map[string][]byte, error) {
				s, err := secrets.Get(ctx, *kekSecret, metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				return s.Data, nil
			})}
		deps.RecoveryPrivateKey = func(ctx context.Context) ([]byte, error) {
			s, err := secrets.Get(ctx, *recoverySecret, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			return s.Data["privateKey"], nil
		}
	}
	if *kmipEndpoint != "" {
		kmipCfg := kmipstore.Config{
			Endpoint:    *kmipEndpoint,
			KeyName:     *kmipKeyName,
			Credentials: *kmipCredentials,
			KeyExchange: kmipstore.KeyExchange(*kmipKeyExchange),
		}
		if events != nil {
			kmipCfg.Event = events(corev1.EventTypeWarning)
		}
		store, err := kmipstore.New(kmipCfg)
		if err != nil {
			klog.Errorf("invalid KMIP key store: %v", err)
			os.Exit(2)
		}
		deps.KeyStores = append(deps.KeyStores, store)
	}
	d := controlplanestorage.New(cfg, deps)
	recoveryID := ""
	if recoveryPublic != nil {
		recoveryID = recoveryPublic.ID()
	}
	klog.Infof("%s %s serving node %s from %s, reserve %d%%, claims from namespace %s, key store %q, recovery key %q",
		controlplanestorage.DriverName, version, cfg.NodeID, cfg.Root, cfg.ReservePercent, cfg.AllowedNamespace,
		cfg.KeyStore, recoveryID)

	server := csicommon.NewNonBlockingGRPCServer()
	server.Start(*endpoint, d.Identity(), d.Controller(), d.Node())
	if kube != nil {
		go d.RunSweeps(context.Background(), controlplanestorage.SweepInterval)
	}
	server.Wait()
}

// kubeClient connects with the pod's ServiceAccount.
func kubeClient() (kubernetes.Interface, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(config)
}

// nodeEvents records events on the node's Node object, the way the kubelet
// does: the reference carries the node's name as its UID. It returns an
// emitter per event type, all through one recorder.
func nodeEvents(kube kubernetes.Interface, node string) func(eventType string) func(reason, message string) {
	broadcaster := record.NewBroadcaster()
	broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: kube.CoreV1().Events("")})
	recorder := broadcaster.NewRecorder(scheme.Scheme,
		corev1.EventSource{Component: controlplanestorage.DriverName, Host: node})
	ref := &corev1.ObjectReference{Kind: "Node", Name: node, UID: types.UID(node)}
	return func(eventType string) func(reason, message string) {
		return func(reason, message string) {
			recorder.Event(ref, eventType, reason, message)
		}
	}
}
