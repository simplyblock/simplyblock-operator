// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The wide zero read: how far into a device the first byte that is not zero
// lies.
//
// A content reading decides blank on the first block, which is what releasing a
// disk costs and what a new volume shows. A caller holding evidence that the
// device was written to once, and a blank reading that contradicts it, needs a
// stronger answer before it formats: whether the device is zero much further in.
// That read lives here, beside the content reading, so that it is made the same
// way: through the same opener, so O_DIRECT, region by region, and bounded by
// the same timeout.

package blockdev

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/simplyblock/atlas/errs/deferrers"
)

// FirstNonZero reports the offset of the first byte in the first n bytes of dev
// that is not zero, and false when every one of them is zero. A device smaller
// than n is read whole. It never writes to the device.
//
// A returned error means part of the span could not be read, and it is never an
// answer of zeros.
func (p *Prober) FirstNonZero(ctx context.Context, dev Device, n int64) (int64, bool, error) {
	if p.cfgErr != nil {
		return 0, false, p.cfgErr
	}
	if n <= 0 {
		return 0, false, fmt.Errorf("blockdev: a span of %d bytes reads nothing, so it says nothing about zeros", n)
	}
	if dev.SizeBytes == 0 {
		return 0, false, errors.New("blockdev: the device reports no size, so how much of it to read is unknown")
	}
	n = min(n, int64(dev.SizeBytes))

	r, err := p.open(ctx, dev)
	if err != nil {
		return 0, false, fmt.Errorf("blockdev: open %s: %w", dev.Path, err)
	}
	defer deferrers.Close(r)

	for off := int64(0); off < n; off += p.regionSize {
		chunk, err := p.readAt(ctx, r, off, min(p.regionSize, n-off))
		if err != nil {
			return 0, false, err
		}
		if i := bytes.IndexFunc(chunk, nonZero); i >= 0 {
			return off + int64(i), true, nil
		}
	}
	return 0, false, nil
}
