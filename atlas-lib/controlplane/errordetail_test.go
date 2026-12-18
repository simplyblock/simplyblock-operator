// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What of a control-plane error response reaches an error message, and through
// it a Kubernetes event or an object's status.
//
// Regression: simplyblock-operator#201. Every failed call embedded the whole
// response body, so a stack trace, an HTML error page from a proxy in front of
// the API, or a multi-kilobyte JSON document went into events and status that
// anyone who can read the object can read.
//
// Regression: simplyblock-operator#1014 review. A sync-replication refusal
// (detail as an object) arrived as raw JSON, a body with a stack trace and no
// message field passed the stack trace through, a validation failure lost the
// field it named, and an error its detail repeated was printed twice.
//
// Regression: simplyblock-operator#184. A response the operator could not parse
// was logged whole. ResponseShape reports its form and keys instead.
//
// Regression: simplyblock-operator#1019. Unicode format characters (category
// Cf) passed through, so a bidi override or isolate in a control-plane message
// could make an event or status message read differently from what it says.

package controlplane

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestErrorDetail(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{name: "an HTTPException", body: `{"detail":"LVol not found"}`, want: "LVol not found"},
		{
			name: "a handler's error and detail",
			body: `{"error":"Preconditions are not met","detail":"site is required"}`,
			want: "Preconditions are not met: site is required",
		},
		{
			name: "a v1 response",
			body: `{"status":false,"error":"Pool not found","results":null}`,
			want: "Pool not found",
		},
		{
			name: "a request validation failure",
			body: `{"detail":[{"loc":["body","name"],"msg":"field required","type":"missing"},` +
				`{"loc":["body","size"],"msg":"value is not a valid integer","type":"int_parsing"}]}`,
			want: "body.name: field required; body.size: value is not a valid integer",
		},
		{
			name: "a sync-replication refusal, whose detail is an object",
			body: `{"detail":{"message":"site is required on a sync-replication cluster","task_id":"t1"}}`,
			want: "site is required on a sync-replication cluster",
		},
		{
			name: "an error the detail repeats",
			body: `{"error":"Control plane unavailable","detail":"Control plane unavailable"}`,
			want: "Control plane unavailable",
		},
		{
			name: "a stack trace without a message",
			body: `{"exception":null,"stacktrace":"Traceback (most recent call last):\n  File \"/app/x.py\""}`,
			want: noErrorMessage,
		},
		{name: "a JSON array", body: `[{"detail":"x"}]`, want: noErrorMessage},
		{
			name: "an exception with its stack trace",
			body: `{"exception":"KeyError: 'uuid'","stacktrace":[["/app/simplyblock_core/db.py",42,"get","x"]]}`,
			want: "KeyError: 'uuid'",
		},
		{name: "plain text", body: "Internal Server Error\n", want: "Internal Server Error"},
		{name: "an HTML page", body: "<html><body><h1>502 Bad Gateway</h1>nginx</body></html>", want: "HTML response omitted"},
		{name: "an empty body", body: "  ", want: "empty response"},
		{name: "JSON without a message", body: `{"results":[1,2,3]}`, want: noErrorMessage},
		{name: "lines folded into one", body: "first line\r\n\tsecond line", want: "first line second line"},
		{
			name: "a bidi override in a detail",
			body: `{"detail":"volume \u202Eevil.lvol not found"}`,
			want: "volume evil.lvol not found",
		},
		{
			name: "bidi isolates in a detail",
			body: `{"detail":"pool \u2066a\u2069, \u2067b\u2069 and \u2068c\u2069 are full"}`,
			want: "pool a, b and c are full",
		},
		{name: "a bidi override in plain text", body: "volume \u202e evil", want: "volume evil"},
		{name: "a format character inside a word is removed, not spaced", body: "vol\u00adume\u200b-1", want: "volume-1"},
		{
			name: "multibyte text unchanged",
			body: `{"detail":"Größe für „daten“ überschritten: 日本語 ✓ é"}`,
			want: "Größe für „daten“ überschritten: 日本語 ✓ é",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ErrorDetail([]byte(tc.body)); got != tc.want {
				t.Errorf("ErrorDetail(%q) = %q, want %q", tc.body, got, tc.want)
			}
		})
	}
}

// A refusal type's Error bounds its parsed message through boundedMessage,
// which must drop format characters the way ErrorDetail does.
func TestBoundedMessageRemovesFormatCharacters(t *testing.T) {
	message := "site \u202Ebeta\u202C is \u2066offline\u2069"
	if got, want := boundedMessage(message), "site beta is offline"; got != want {
		t.Errorf("boundedMessage(%q) = %q, want %q", message, got, want)
	}
}

func TestErrorDetailIsBounded(t *testing.T) {
	for name, body := range map[string]string{
		"plain text": strings.Repeat("x", 10_000),
		"a detail":   `{"detail":"` + strings.Repeat("é", 10_000) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			got := ErrorDetail([]byte(body))
			if n := utf8.RuneCountInString(got); n > maxErrorDetail+1 {
				t.Errorf("%d characters, want at most %d", n, maxErrorDetail+1)
			}
			if !utf8.ValidString(got) {
				t.Errorf("cut inside a character: %q", got[len(got)-8:])
			}
			if !strings.HasSuffix(got, "…") {
				t.Errorf("a cut detail does not say so: %q", got[len(got)-8:])
			}
		})
	}
}

func TestResponseShape(t *testing.T) {
	for body, want := range map[string]string{
		"":                                    "empty",
		"<html><body>502</body></html>":       "HTML, 29 bytes",
		"Internal Server Error":               "not JSON, 21 bytes",
		`[{"id":"a"},{"id":"b"}]`:             "JSON array of 2, 23 bytes",
		`{"pool":{"key":"s3cr3t"},"ok":true}`: "JSON object, 35 bytes, keys [ok pool]",
	} {
		if got := ResponseShape([]byte(body)); got != want {
			t.Errorf("ResponseShape(%q) = %q, want %q", body, got, want)
		}
	}
}
