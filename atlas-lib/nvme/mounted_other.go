// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

// DeviceNumberAt off Unix, where a file has no major:minor device number. The
// package still has to build there: the simplyblock-upgrade tool ships for
// Windows and imports this package through atlas/lvol without calling this.

package nvme

import (
	"fmt"

	"github.com/simplyblock/atlas/errs"
)

// DeviceNumberAt is unavailable off Unix: there is no device number to read.
func DeviceNumberAt(path string) (string, error) {
	return "", fmt.Errorf("nvme: device number of %s: %w", path, errs.ErrUnsupported)
}
