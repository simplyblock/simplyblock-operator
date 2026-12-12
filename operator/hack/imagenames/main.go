// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The command that writes internal/images/names.go from the base file
// (design-image-list.md §6.3). It lives in hack/ because it is build tooling
// and ships in no binary. The generation itself is images.GenerateNames, whose
// test holds names.go to the base file.
//
// Usage: go run ./hack/imagenames <images.yaml> <names.go>
package main

import (
	"fmt"
	"os"

	"github.com/simplyblock/simplyblock-operator/internal/images"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: imagenames <images.yaml> <names.go>")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "imagenames:", err)
		os.Exit(1)
	}
}

func run(in, out string) error {
	data, err := os.ReadFile(in)
	if err != nil {
		return err
	}
	l, err := images.Parse(data)
	if err != nil {
		return err
	}
	src, err := images.GenerateNames(l)
	if err != nil {
		return err
	}
	return os.WriteFile(out, src, 0o644)
}
