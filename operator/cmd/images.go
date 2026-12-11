// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The images subcommand of the manager binary (design-image-list.md §6.6),
// which answers what the operator deploys without changing anything:
//
//	/manager images list     what the list resolves to on a stated
//	                         environment, without a cluster
//	/manager images resolve  every image in use on the cluster, with
//	                         objects and overrides layered over it
//
// It lives beside main because it reads the same image list, environment
// variables, and cluster the manager does: run in the operator's pod, it
// resolves exactly what the operator deploys.

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/simplyblock/atlas/inventory"
	"github.com/simplyblock/atlas/kube/served"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	controlplanecontroller "github.com/simplyblock/simplyblock-operator/internal/controllers/controlplane"
	"github.com/simplyblock/simplyblock-operator/internal/images"
	"github.com/simplyblock/simplyblock-operator/internal/ownimage"
	"github.com/simplyblock/simplyblock-operator/internal/volumemigration"
)

// imageConfigFromEnv is the resolver configuration the manager runs with,
// from its environment, on the given distribution.
func imageConfigFromEnv(
	distribution inventory.Distribution, newest images.NewestFunc, resourceServed images.ServedFunc,
) images.Config {
	return images.Config{
		ListPath:       os.Getenv("SB_IMAGE_LIST"),
		Distribution:   distribution,
		Channel:        os.Getenv("SB_IMAGE_CHANNEL"),
		MirrorRegistry: os.Getenv("SB_IMAGE_MIRROR_REGISTRY"),
		OperatorImage:  os.Getenv(ownimage.Env),
		Newest:         newest,
		Served:         resourceServed,
		// Until the image ConfigMaps exist, the image environment variables an
		// installation sets are the overrides of their entries.
		EnvOverrides: map[images.Name]string{
			images.NUMAPlugin:              os.Getenv(controlplanecontroller.NUMAPluginImageEnv),
			images.Name(images.Rebalancer): os.Getenv(volumemigration.RebalancerImageEnvVar),
		},
	}
}

// runImages runs the subcommand and returns the process's exit status.
func runImages(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: manager images list|resolve [flags]")
		return 2
	}
	var err error
	switch args[0] {
	case "list":
		err = imagesList(args[1:], stdout)
	case "resolve":
		err = imagesResolve(context.Background(), args[1:], stdin, stdout)
	default:
		err = fmt.Errorf("unknown images command %q, want list or resolve", args[0])
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "images:", err)
		return 1
	}
	return 0
}

// imagesList prints what the list resolves to on a stated environment,
// channel, and set of served group versions. It needs no cluster.
func imagesList(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("images list", flag.ContinueOnError)
	list := fs.String("list", os.Getenv("SB_IMAGE_LIST"), "the image list to read (default /etc/simplyblock/images.yaml)")
	environment := fs.String("environment", string(inventory.DistributionVanilla), "the distribution to resolve for")
	channel := fs.String("channel", os.Getenv("SB_IMAGE_CHANNEL"), "the installation channel (default Upstream)")
	servedList := fs.String("served", "", "comma-separated group versions the cluster serves")
	operatorImage := fs.String("operator-image", os.Getenv(ownimage.Env),
		"the operator image a base file's placeholders take their tag from")
	mirror := fs.String("mirror-registry", "", "the mirror registry to rewrite to")
	if err := fs.Parse(args); err != nil {
		return err
	}
	distribution := inventory.Distribution(*environment)
	if !slices.Contains(inventory.Distributions(), distribution) {
		return fmt.Errorf("--environment %s is not a distribution, want one of %v", distribution, inventory.Distributions())
	}
	servedVersions := map[string]bool{}
	for _, gv := range strings.Split(*servedList, ",") {
		if gv = strings.TrimSpace(gv); gv != "" {
			servedVersions[gv] = true
		}
	}
	r, err := images.NewResolver(images.Config{
		ListPath:       *list,
		Distribution:   distribution,
		Channel:        *channel,
		MirrorRegistry: *mirror,
		OperatorImage:  *operatorImage,
		Newest: func(_ context.Context, group string, versions ...string) (string, error) {
			for _, v := range versions {
				if servedVersions[schema.GroupVersion{Group: group, Version: v}.String()] {
					return v, nil
				}
			}
			return "", nil
		},
		// A version --served names serves every resource an alternative names
		// at it.
		Served: func(_ context.Context, gvr schema.GroupVersionResource) (bool, error) {
			return servedVersions[gvr.GroupVersion().String()], nil
		},
	})
	if err != nil {
		return err
	}
	defaults, err := r.Defaults(context.Background())
	if err != nil {
		return err
	}
	return printYAML(stdout, defaults)
}

// resolveQuery builds the query of images resolve from its flags, and names the
// namespace whose image ConfigMaps it reads.
func resolveQuery(args []string, stdin io.Reader) (images.Query, string, error) {
	fs := flag.NewFlagSet("images resolve", flag.ContinueOnError)
	var overrides, objectFiles stringList
	fs.Var(&overrides, "override", "<entry>=<image>, an override layered over the installation's (repeatable)")
	fs.Var(&objectFiles, "object-file",
		"a manifest of objects layered over the live ones, - for standard input (repeatable)")
	object := fs.String("object", "", "<Kind>/<namespace>/<name>: print only the images that object's spec sets")
	namespace := fs.String("namespace", "", "the namespace of an object from --object-file that names none")
	operatorNamespace := fs.String("operator-namespace", imagesNamespace(),
		"the operator's namespace, whose image ConfigMaps are read")
	if err := fs.Parse(args); err != nil {
		return images.Query{}, "", err
	}
	stdinReads := 0
	for _, f := range objectFiles {
		if f == "-" {
			stdinReads++
		}
	}
	if stdinReads > 1 {
		return images.Query{}, "", fmt.Errorf("--object-file - reads standard input, which can be read once")
	}
	q := images.Query{Overrides: map[images.Name]string{}, Object: *object}
	for _, o := range overrides {
		name, image, ok := strings.Cut(o, "=")
		if !ok || name == "" || image == "" {
			return images.Query{}, "", fmt.Errorf("--override %q is not <entry>=<image>", o)
		}
		q.Overrides[images.Name(name)] = image
	}
	for _, path := range objectFiles {
		raw, err := readInput(path, stdin)
		if err != nil {
			return images.Query{}, "", err
		}
		objs, err := decodeObjects(raw)
		if err != nil {
			return images.Query{}, "", fmt.Errorf("%s: %w", path, err)
		}
		for _, obj := range objs {
			if obj.GetNamespace() == "" {
				obj.SetNamespace(*namespace)
			}
		}
		q.Objects = append(q.Objects, objs...)
	}
	return q, *operatorNamespace, nil
}

// imagesResolve prints every image in use on the cluster the process runs
// against, with the flags' query layered over it.
func imagesResolve(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	q, operatorNamespace, err := resolveQuery(args, stdin)
	if err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return err
	}
	nodeClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	distribution, err := clusterDistribution(ctx, disco, func(ctx context.Context) ([]corev1.Node, error) {
		list, err := nodeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		return list.Items, nil
	})
	if err != nil {
		return err
	}
	cache := &served.Cache{Discovery: disco, TTL: served.DefaultTTL}
	scheme := runtime.NewScheme()
	if err := simplyblockv1alpha2.AddToScheme(scheme); err != nil {
		return err
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		return err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	imageConfig := imageConfigFromEnv(distribution, cache.NewestVersion, cache.ResourceServed)
	imageConfig.Overrides = &images.ConfigMapOverrides{Reader: c, Namespace: operatorNamespace}
	r, err := images.NewResolver(imageConfig)
	if err != nil {
		return err
	}
	resolutions, err := r.Inspect(ctx, c, q)
	if err != nil {
		return err
	}
	return printYAML(stdout, resolutions)
}

// imagesNamespace is the default of --operator-namespace: the pod's own
// namespace, run in the operator's pod, and simplyblock elsewhere.
func imagesNamespace() string {
	raw, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil || strings.TrimSpace(string(raw)) == "" {
		return "simplyblock"
	}
	return strings.TrimSpace(string(raw))
}

// decodeObjects decodes every document of a manifest into its typed objects.
// A document holding nothing but comments is skipped, and a list, kubectl's
// v1 List or a kind's own, contributes its items.
func decodeObjects(raw []byte) ([]client.Object, error) {
	scheme := runtime.NewScheme()
	if err := simplyblockv1alpha2.AddToScheme(scheme); err != nil {
		return nil, err
	}
	decoder := serializer.NewCodecFactory(scheme).UniversalDeserializer()
	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(raw)))
	var out []client.Object
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		objs, err := decodeDocument(decoder, doc)
		if err != nil {
			return nil, err
		}
		out = append(out, objs...)
	}
}

// decodeDocument decodes one document into the objects it holds.
func decodeDocument(decoder runtime.Decoder, doc []byte) ([]client.Object, error) {
	var generic map[string]any
	if err := yaml.Unmarshal(doc, &generic); err != nil {
		return nil, err
	}
	if len(generic) == 0 {
		return nil, nil
	}
	if generic["kind"] == "List" && generic["apiVersion"] == "v1" {
		items, _ := generic["items"].([]any)
		var out []client.Object
		for _, item := range items {
			raw, err := yaml.Marshal(item)
			if err != nil {
				return nil, err
			}
			objs, err := decodeDocument(decoder, raw)
			if err != nil {
				return nil, err
			}
			out = append(out, objs...)
		}
		return out, nil
	}
	obj, _, err := decoder.Decode(doc, nil, nil)
	if err != nil {
		return nil, err
	}
	if meta.IsListType(obj) {
		items, err := meta.ExtractList(obj)
		if err != nil {
			return nil, err
		}
		var out []client.Object
		for _, item := range items {
			if cobj, ok := item.(client.Object); ok {
				out = append(out, cobj)
			}
		}
		return out, nil
	}
	cobj, ok := obj.(client.Object)
	if !ok {
		return nil, fmt.Errorf("%T is not an object", obj)
	}
	return []client.Object{cobj}, nil
}

func readInput(path string, stdin io.Reader) ([]byte, error) {
	if path == "-" {
		return io.ReadAll(stdin)
	}
	return os.ReadFile(path)
}

func printYAML(w io.Writer, v any) error {
	out, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(out)
	return err
}

// stringList is a repeatable string flag.
type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }
