// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The CRDs controller-gen writes into this directory, embedded for the Go code
// that reads them. These are the CRDs every install channel applies; the
// converted kinds serve v1alpha2 alone here, and the upgrade tool takes their
// two-version form from config/crd/conversion.
//
// An embed directive cannot reach outside the directory of the file that
// declares it, so the declaration sits next to the generated files instead of
// in the package that uses them. The upgrade tool imports this package rather than
// carrying a copy of its own.

package bases

import "embed"

// FS holds every generated CRD. The pattern is deliberately narrow: a stray
// file in the directory would otherwise be embedded and then fail to parse as
// a CRD at run time, which is a failure the build should have had.
//
//go:embed *.yaml
var FS embed.FS
