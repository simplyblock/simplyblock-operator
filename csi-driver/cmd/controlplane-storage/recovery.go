// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The recovery commands an administrator runs outside the cluster
// (design-controlplane-storage.md §5.9.4): generating a recovery key, and
// opening one volume's recovery copy on a node whose cluster is gone.

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/simplyblock/csi-driver/internal/controlplanestorage"
)

const recoveryUsage = `usage:
  controlplane-storage recovery keygen --out <file>
      Write a new private recovery key to <file>, readable by its owner only,
      and print the public key for spec.source.local.localStorage.encryption.recoveryKey.
  controlplane-storage recovery key --private-key <file> <metadata file>
      Print the volume key of the volume the metadata file describes, for
      cryptsetup open --key-file -.
`

// recovery runs one recovery command and returns its exit code.
func recovery(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, recoveryUsage)
		return 2
	}
	var err error
	switch args[0] {
	case "keygen":
		err = keygen(args[1:], stdout)
	case "key":
		err = printKey(args[1:], stdout)
	default:
		err = fmt.Errorf("unknown command %q", args[0])
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n\n%s", err, recoveryUsage)
		return 1
	}
	return 0
}

func keygen(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	out := fs.String("out", "", "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("keygen needs --out")
	}
	private, public, id, err := controlplanestorage.GenerateRecoveryKey()
	if err != nil {
		return err
	}
	// O_EXCL keeps an existing key from being overwritten.
	f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(f, private); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "id: %s\npublic key: %s\n", id, public)
	return err
}

func printKey(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("key", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	privateFile := fs.String("private-key", "", "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *privateFile == "" || fs.NArg() != 1 {
		return errors.New("key needs --private-key and one metadata file")
	}
	private, err := os.ReadFile(*privateFile)
	if err != nil {
		return err
	}
	meta, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return err
	}
	key, err := controlplanestorage.RecoverVolumeKey(private, meta)
	if err != nil {
		return err
	}
	_, err = stdout.Write(key)
	return err
}
