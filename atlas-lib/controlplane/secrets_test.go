// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests that a secret the control plane writes into an error message is
// masked before the message reaches a log, an event, or a status.
//
// Regression: simplyblock-operator#184. The control plane's messages can echo
// the request or the object they refuse, and a key, password, or cluster secret
// in one was printed as it arrived.

package controlplane

import (
	"strings"
	"testing"
)

func TestErrorDetailMasksSecrets(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "a Python dict in the detail",
			body: `{"detail":"bad params {'name': 'vol1', 'crypto_key1': 'aa11', 'crypto_key2': 'bb22'}"}`,
			want: "bad params {'name': 'vol1', 'crypto_key1': '**********', 'crypto_key2': '**********'}",
		},
		{
			name: "a JSON object in the error",
			body: `{"error":"create failed: {\"secret\": \"cs-123\", \"grafana_secret\": \"gs-456\"}"}`,
			want: `create failed: {"secret": "**********", "grafana_secret": "**********"}`,
		},
		{
			name: "key=value pairs in plain text",
			body: "login refused for cli_pass=hunter2 password=pw1, psk=NVMeTLSkey-1:01:abc",
			want: "login refused for cli_pass=********** password=**********, psk=**********",
		},
		{
			name: "DHCHAP and S3 credentials",
			body: `{"detail":"dhchap_key: DHHC-1:00:abc dhchap_ctrlr_key: DHHC-1:00:def secret_access_key: wJalr"}`,
			want: "dhchap_key: ********** dhchap_ctrlr_key: ********** secret_access_key: **********",
		},
		{
			name: "a message that only names a secret",
			body: `{"detail":"the cluster secret is wrong"}`,
			want: "the cluster secret is wrong",
		},
		{
			name: "an exception named like a key",
			body: `{"exception":"KeyError: 'uuid'"}`,
			want: "KeyError: 'uuid'",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ErrorDetail([]byte(tc.body))
			if got != tc.want {
				t.Errorf("ErrorDetail = %q, want %q", got, tc.want)
			}
			for _, secret := range []string{"aa11", "bb22", "cs-123", "gs-456", "hunter2", "pw1", "abc", "def", "wJalr"} {
				if strings.Contains(got, secret) && !strings.Contains(tc.want, secret) {
					t.Errorf("the secret %q reached the message: %q", secret, got)
				}
			}
		})
	}
}
