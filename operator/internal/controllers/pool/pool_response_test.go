// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a pool response without an identity says as an error.
//
// The error reaches the StoragePool's status, so it carries what the response
// says and not the response as it arrived.

package pool

import (
	"strings"
	"testing"
)

// Regression: simplyblock-operator#1014 review. A pool response carrying
// neither an id nor a UUID was quoted whole in the error, stack trace included.
func TestAPoolResponseWithoutAnIdentityIsNotQuotedWhole(t *testing.T) {
	_, err := parsePoolResponse([]byte(
		`{"stacktrace":"Traceback (most recent call last): File \"/app/x.py\"","pool_name":"p1"}`))
	if err == nil {
		t.Fatal("a response without an id or a uuid was accepted")
	}
	if strings.Contains(err.Error(), "Traceback") {
		t.Errorf("err = %q, want the response left out", err)
	}
	if !strings.Contains(err.Error(), "neither an id nor a uuid") {
		t.Errorf("err = %q, want it to say what is missing", err)
	}
}
