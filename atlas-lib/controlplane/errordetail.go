// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What of a control-plane error response an error message carries.
//
// An error built from a failed call travels further than the log: the
// operator's reconcilers put it in Kubernetes events and status messages, which
// anyone who can read the object can read, and the CSI driver returns it to the
// container orchestrator. So the message carries what the control plane meant
// to say, the error and its detail, and not the response as it arrived. A stack
// trace, an HTML page from a proxy in front of the API, or a JSON document with
// no message is left out, and what remains is one line of bounded length. A
// response that cannot be parsed is reported by ResponseShape, never whole.
//
// It lives here, beside StatusError, because both consumers read control-plane
// responses: the atlas client through StatusError, and the operator's own
// webapi client at each call site.

package controlplane

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxErrorDetail is the most characters of a response an error message carries.
// It is enough for any message the control plane writes on purpose.
const maxErrorDetail = 256

// noErrorMessage stands for a JSON response that carries no message field. The
// document itself is left out: it may be a stack trace, or a whole listing.
const noErrorMessage = "no error message in the response"

// messageKeys are the message fields of a control-plane error, in the order
// they are joined. exception is the storage-node API's, sent beside a
// stacktrace that is deliberately never read.
var messageKeys = []string{"error", "message", "exception", "detail"}

// ErrorDetail is the part of an error response worth putting in an error
// message: the control plane's own error and detail when the body is JSON, and
// otherwise the body itself, folded onto one line and cut to maxErrorDetail
// characters. An HTML page, and a JSON document without a message, are never
// included.
func ErrorDetail(body []byte) string {
	text := strings.TrimSpace(string(body))
	switch {
	case text == "":
		return "empty response"
	case strings.HasPrefix(text, "<"):
		return "HTML response omitted"
	}
	var doc any
	if json.Unmarshal([]byte(text), &doc) == nil {
		text = noErrorMessage
		switch doc.(type) {
		case string, map[string]any:
			if message := messageOf(doc); message != "" {
				text = message
			}
		}
	}
	return bounded(oneLine(text))
}

// messageOf is a message field as text. A string is the message. An object is
// a structured message, such as a sync-replication refusal's
// {"message": ..., "task_id": ...}, read through the same keys as the response
// itself, with a part that repeats an earlier one left out. A list is a request
// validation failure, read as each problem's location and message.
func messageOf(v any) string {
	switch v := v.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		var parts []string
		for _, key := range messageKeys {
			part := messageOf(v[key])
			if part != "" && !slices.Contains(parts, part) {
				parts = append(parts, part)
			}
		}
		return strings.Join(parts, ": ")
	case []any:
		var problems []string
		for _, item := range v {
			if problem := validationProblem(item); problem != "" {
				problems = append(problems, problem)
			}
		}
		return strings.Join(problems, "; ")
	}
	return ""
}

// validationProblem is one entry of a request validation failure as its
// location and message: {"loc": ["body", "size"], "msg": "Field required"}
// reads as body.size: Field required. An entry without a msg is skipped, and one
// without a loc is its msg.
func validationProblem(item any) string {
	problem, ok := item.(map[string]any)
	if !ok {
		return ""
	}
	msg, _ := problem["msg"].(string)
	if msg = strings.TrimSpace(msg); msg == "" {
		return ""
	}
	loc, _ := problem["loc"].([]any)
	var path []string
	for _, step := range loc {
		switch step := step.(type) {
		case string:
			path = append(path, step)
		case float64:
			path = append(path, strconv.FormatFloat(step, 'f', -1, 64))
		}
	}
	if len(path) == 0 {
		return msg
	}
	return strings.Join(path, ".") + ": " + msg
}

// boundedMessage is a message already parsed out of a response, cut the way
// ErrorDetail cuts one: on one line, without format characters, and to
// maxErrorDetail characters. A refusal type keeps its parsed message whole in
// its field and calls this from Error.
func boundedMessage(message string) string {
	return bounded(oneLine(message))
}

// oneLine folds every run of whitespace and control characters into one space,
// so a message stays one line in an event and in a status column. Format
// characters (Unicode category Cf) are removed first: a bidi override or
// isolate would make the message read differently from what it says. They are
// dropped rather than spaced because they have no width: a soft hyphen or a
// zero-width joiner inside a word leaves the word whole, as it was displayed.
func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
}

// bounded cuts s to maxErrorDetail characters, never inside one, and marks the
// cut.
func bounded(s string) string {
	if utf8.RuneCountInString(s) <= maxErrorDetail {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxErrorDetail]) + "…"
}

// ResponseShape describes a response without any of its values: its form, its
// size, and for a JSON object its top-level keys. It is what to log when a
// response cannot be parsed, since such a response may carry anything.
func ResponseShape(body []byte) string {
	text := strings.TrimSpace(string(body))
	var doc any
	switch {
	case text == "":
		return "empty"
	case strings.HasPrefix(text, "<"):
		return fmt.Sprintf("HTML, %d bytes", len(body))
	case json.Unmarshal([]byte(text), &doc) != nil:
		return fmt.Sprintf("not JSON, %d bytes", len(body))
	}
	switch doc := doc.(type) {
	case map[string]any:
		keys := slices.Sorted(maps.Keys(doc))
		return bounded(oneLine(fmt.Sprintf("JSON object, %d bytes, keys %v", len(body), keys)))
	case []any:
		return fmt.Sprintf("JSON array of %d, %d bytes", len(doc), len(body))
	default:
		return fmt.Sprintf("JSON %T, %d bytes", doc, len(body))
	}
}
