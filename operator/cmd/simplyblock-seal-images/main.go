// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Command simplyblock-seal-images seals the image list for a release
// (design-image-list.md §5.2): it reads the base file, resolves every tag to
// its manifest-list digest, checks every image, and writes the sealed file and
// images.txt. Its related-images and image subcommands print, from a sealed
// file, what the OLM bundle and the chart write (§5.4). The release workflow
// runs it after every build job, and nothing it writes is committed.
//
// Registry credentials come from the Docker configuration, as `docker login`
// writes it, so the workflow's login steps reach every registry the list
// names, registry.redhat.io included.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/simplyblock/atlas/inventory"

	"github.com/simplyblock/simplyblock-operator/internal/images"
	"github.com/simplyblock/simplyblock-operator/internal/images/seal"
)

// runTo runs one subcommand: related-images and image read a sealed file and
// print what the bundle and the chart write (§5.4), and anything else seals.
func runTo(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case "related-images":
			return relatedImages(args[1:], stdout, stderr)
		case "image":
			return entryImage(args[1:], stdout, stderr)
		}
	}
	return run(ctx, args, stderr)
}

// readList reads and validates a list.
func readList(path string) (*images.List, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return images.Parse(raw)
}

// relatedImages prints the CSV's spec.relatedImages for a channel as JSON,
// which yq reads as the field's value.
func relatedImages(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("related-images", flag.ContinueOnError)
	fs.SetOutput(stderr)
	list := fs.String("list", "images.yaml", "the sealed file")
	env := fs.String("environment", string(inventory.DistributionOpenShift), "the distribution the bundle installs on")
	channel := fs.String("channel", string(images.ChannelUpstream), "the channel the bundle states")
	if err := fs.Parse(args); err != nil {
		return err
	}
	l, err := readList(*list)
	if err != nil {
		return err
	}
	related, err := l.RelatedImages(inventory.Distribution(*env), images.Channel(*channel))
	if err != nil {
		return err
	}
	if len(related) == 0 {
		return fmt.Errorf("no image of %s resolves on %s under channel %s", *list, *env, *channel)
	}
	out, err := json.Marshal(related)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(out))
	return err
}

// entryImage prints the image an entry resolves to under a channel where no
// API version its alternatives name is served.
func entryImage(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("image", flag.ContinueOnError)
	fs.SetOutput(stderr)
	list := fs.String("list", "images.yaml", "the sealed file")
	env := fs.String("environment", string(inventory.DistributionVanilla), "the distribution to resolve for")
	channel := fs.String("channel", string(images.ChannelUpstream), "the channel to resolve under")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("image takes one entry name")
	}
	l, err := readList(*list)
	if err != nil {
		return err
	}
	image, err := l.DefaultImage(images.Name(fs.Arg(0)), inventory.Distribution(*env), images.Channel(*channel))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, image)
	return err
}

func run(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("simplyblock-seal-images", flag.ContinueOnError)
	fs.SetOutput(stderr)
	base := fs.String("base", "images.yaml", "the base file to seal")
	release := fs.String("release", "", "the release tag, such as v26.4.0")
	sealed := fs.String("sealed", "images.sealed.yaml", "where to write the sealed file")
	mirror := fs.String("mirror-list", "images.txt", "where to write images.txt")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *release == "" {
		return errors.New("--release is required")
	}
	raw, err := os.ReadFile(*base)
	if err != nil {
		return err
	}
	res, err := seal.Seal(ctx, raw, seal.Options{
		Release: *release,
		Remote:  []remote.Option{remote.WithAuthFromKeychain(authn.DefaultKeychain)},
	})
	if err != nil {
		return err
	}
	if err := os.WriteFile(*sealed, res.Sealed, 0o644); err != nil { //nolint:gosec // a release asset, read by everyone
		return err
	}
	return os.WriteFile(*mirror, []byte(strings.Join(res.Mirror, "\n")+"\n"), 0o644) //nolint:gosec // as above
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := runTo(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "simplyblock-seal-images:", err)
		os.Exit(1)
	}
}
