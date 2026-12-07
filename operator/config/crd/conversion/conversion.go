// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The converted kinds' CRDs as the upgrade tool applies them: serving v1alpha1
// and v1alpha2, with the conversion stanza that points at the conversion
// webhook.
//
// hack/split-converted-crds.sh writes these files from controller-gen's output
// and removes v1alpha1 from the same kinds in config/crd/bases, which is what
// the Helm chart, the OLM bundle, and the Kustomize installer install. Only the
// upgrade tool deploys the conversion webhook, so only the upgrade tool carries
// a CRD that dials it. The declaration sits next to the files because an embed
// directive cannot reach outside its own directory.

package conversion

import "embed"

// FS holds the two-version CRD of every kind in config/crd/converted-kinds.txt.
//
//go:embed *.yaml
var FS embed.FS
