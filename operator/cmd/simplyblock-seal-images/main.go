// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Command simplyblock-seal-images seals the image list for a release
// (design-image-list.md §5.2): it reads the base file, resolves every tag to
// its manifest-list digest, checks every image, and writes the sealed file and
// images.txt. The release workflow runs it after every build job, and nothing
// it writes is committed.
//
// Registry credentials come from the Docker configuration, as `docker login`
// writes it, so the workflow's login steps reach every registry the list
// names, registry.redhat.io included.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/simplyblock/simplyblock-operator/internal/images/seal"
)

func run(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("simplyblock-seal-images", flag.ContinueOnError)
	fs.SetOutput(stderr)
	base := fs.String("base", "images.yaml", "the base file to seal")
	release := fs.String("release", "", "the release tag, such as v26.4.0")
	operatorImage := fs.String("operator-image", "", "the released operator image, listed in images.txt")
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
		Release:       *release,
		OperatorImage: *operatorImage,
		Remote:        []remote.Option{remote.WithAuthFromKeychain(authn.DefaultKeychain)},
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
	if err := run(ctx, os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "simplyblock-seal-images:", err)
		os.Exit(1)
	}
}
