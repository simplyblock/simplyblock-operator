// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Masking of secrets the control plane writes into a message. ErrorDetail runs
// every message through it, so a message that echoes a key or a password never
// reaches a log, an event, or a status as it arrived. The key names follow
// sbcli's SENSITIVE_RPC_PARAMS and its SecretStr fields, and the mask is
// SecretStr's own.

package controlplane

import (
	"regexp"
	"strings"
)

// secretMask replaces a secret's value. It is what sbcli prints for a SecretStr.
const secretMask = "**********"

// secretAssignment matches a secret-named key, its ':' or '=', and its value,
// quoted or bare: a Python dict, a JSON object, or key=value text in a message.
var secretAssignment = regexp.MustCompile(`(?i)\b(?:[a-z0-9_]*(?:secret|password|passwd|cli_pass|crypto_key|` +
	`dhchap_key|dhchap_ctrlr_key|private_key|token)[a-z0-9_]*|key2?|psk)\b["']?\s*[:=]\s*` +
	`("[^"]*"|'[^']*'|[^\s,;&}\]]+)`)

// maskSecrets replaces the value of every secret-named key in s with secretMask,
// keeping its quotes.
func maskSecrets(s string) string {
	matches := secretAssignment.FindAllStringSubmatchIndex(s, -1)
	if matches == nil {
		return s
	}
	var out strings.Builder
	last := 0
	for _, m := range matches {
		start, end := m[2], m[3]
		out.WriteString(s[last:start])
		if quote := s[start]; quote == '"' || quote == '\'' {
			out.WriteByte(quote)
			out.WriteString(secretMask)
			out.WriteByte(quote)
		} else {
			out.WriteString(secretMask)
		}
		last = end
	}
	out.WriteString(s[last:])
	return out.String()
}
