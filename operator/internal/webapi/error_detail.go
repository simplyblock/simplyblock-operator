// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What of a control-plane error response an error message carries.
//
// The rule lives in atlas-lib, beside the atlas client's StatusError, which
// applies it too. This is the same function under the package the operator's
// call sites already import, so the webapi client and the atlas client bound a
// response the same way.

package webapi

import "github.com/simplyblock/atlas/controlplane"

// ErrorDetail is controlplane.ErrorDetail: the control plane's own message in
// an error response, on one line and bounded, with a stack trace, an HTML page,
// or a JSON document without a message left out.
func ErrorDetail(body []byte) string { return controlplane.ErrorDetail(body) }

// ResponseShape is controlplane.ResponseShape: a response's form, size, and
// top-level keys, without its values, for logging one that cannot be parsed.
func ResponseShape(body []byte) string { return controlplane.ResponseShape(body) }
