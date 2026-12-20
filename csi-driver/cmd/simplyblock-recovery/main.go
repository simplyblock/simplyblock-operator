// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// simplyblock-recovery, the tool an administrator runs outside the cluster for
// the recovery key of encrypted control-plane volumes
// (design-controlplane-storage.md §5.9.4): it generates a recovery key, and
// opens one volume's recovery copy on a node whose cluster is gone.
//
// It is a binary of its own, released for every platform, so the key is
// generated on a workstation with nothing else installed. It imports the
// standard library and internal/recoverykey only, which the build checks.

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/simplyblock/csi-driver/internal/recoverykey"
)

// version is set at build time through the linker flag -X main.version.
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

const usage = `usage:
  simplyblock-recovery keygen --out <file>
      Write a new private recovery key to <file>, readable by its owner only,
      and print the public key for controlplane.localStorage.encryption.recoveryKey.
  simplyblock-recovery key --private-key <file> <metadata file>
      Print the volume key of the volume the metadata file describes, for
      cryptsetup open --key-file -.
  simplyblock-recovery version
`

// run runs one command and returns its exit code.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "keygen":
		err = keygen(args[1:], stdout)
	case "key":
		err = printKey(args[1:], stdout)
	case "version":
		_, err = fmt.Fprintln(stdout, version)
	default:
		err = fmt.Errorf("unknown command %q", args[0])
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n\n%s", err, usage)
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
	private, public, id, err := recoverykey.Generate()
	if err != nil {
		return err
	}
	// O_EXCL keeps an existing key from being overwritten.
	f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := fmt.Fprintln(f, private)
	if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
		// A partial key file is worse than none.
		_ = os.Remove(*out)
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
	defer clear(private)
	meta, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return err
	}
	key, err := recoverykey.Recover(private, meta)
	if err != nil {
		return err
	}
	defer clear(key)
	_, err = stdout.Write(key)
	return err
}
