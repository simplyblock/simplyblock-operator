// What of a control-plane error response an error message carries.
//
// An error built from a failed call travels further than the log: reconcilers
// put it in Kubernetes events and in status messages, which anyone who can read
// the object can read, and which audit and monitoring pipelines keep. So the
// message carries what the control plane meant to say, the error and its
// detail, and not the response as it arrived. A stack trace, an HTML page from a
// proxy in front of the API, or a document without a message is left out, and
// what remains is one line of bounded length. The caller logs the whole body
// when it needs it.

package webapi

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxErrorDetail is the most characters of a response an error message carries.
// It is enough for any message the control plane writes on purpose.
const maxErrorDetail = 256

// ErrorDetail is the part of an error response worth putting in an error
// message: the control plane's own error and detail when the body is JSON that
// carries them, and otherwise the body itself, folded onto one line and cut to
// maxErrorDetail characters. An HTML page is never included.
func ErrorDetail(body []byte) string {
	text := strings.TrimSpace(string(body))
	switch {
	case text == "":
		return "empty response"
	case strings.HasPrefix(text, "<"):
		return "HTML response omitted"
	}
	if message, ok := jsonMessage(text); ok {
		text = message
	}
	return bounded(oneLine(text))
}

// jsonMessage reads the message fields of a JSON error body, in the order the
// control plane writes them. It reports false for a body that is not a JSON
// object or carries none of them.
func jsonMessage(text string) (string, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &fields); err != nil {
		return "", false
	}
	var parts []string
	// exception is the storage-node API's, sent beside a stacktrace that is
	// deliberately not read.
	for _, key := range []string{"error", "message", "exception", "detail"} {
		if part := messageText(fields[key]); part != "" {
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, ": "), true
}

// messageText is a message field as text: a string as it is, and a request
// validation failure's list of problems as their messages.
func messageText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var problems []struct {
		Msg string `json:"msg"`
	}
	if json.Unmarshal(raw, &problems) == nil {
		var msgs []string
		for _, p := range problems {
			if p.Msg != "" {
				msgs = append(msgs, p.Msg)
			}
		}
		return strings.Join(msgs, "; ")
	}
	return ""
}

// oneLine folds every run of whitespace and control characters into one space,
// so a message stays one line in an event and in a status column.
func oneLine(s string) string {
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
