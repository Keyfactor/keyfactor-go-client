// Copyright 2024 Keyfactor
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// sendErrorResponse sends one GET that the server answers with status and body, and returns the error.
func sendErrorResponse(t *testing.T, status int, body string) error {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	resp, err := newErrorTestClient(srv).sendRequest(
		&request{Method: http.MethodGet, Endpoint: "Test/Path", Headers: &apiHeaders{}},
	)
	if err == nil {
		t.Fatalf("want an error for HTTP %d, got response %v", status, resp)
	}
	return err
}

func TestCommandError_HasErrorCode(t *testing.T) {
	e := &CommandError{ErrorCode: "0xA011000D", FailedOperationCodes: []string{"0xA0110010"}}
	for _, tc := range []struct {
		name string
		e    *CommandError
		code string
		want bool
	}{
		{"top-level code", e, "0xA011000D", true},
		{"case-insensitive", e, "0xa011000d", true},
		{"failed operation code", e, "0xa0110010", true},
		{"other code", e, "0xA011000F", false},
		{"empty code never matches", &CommandError{}, "", false},
		{"nil receiver", nil, "0xA011000D", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.e.HasErrorCode(tc.code); got != tc.want {
				t.Errorf("HasErrorCode(%q) = %v, want %v", tc.code, got, tc.want)
			}
		})
	}
}

func TestSendRequest_ErrorBodyBecomesCommandError(t *testing.T) {
	err := sendErrorResponse(t, http.StatusBadRequest, `{"ErrorCode":"0xA011000D","Message":"job exists"}`)
	if err.Error() != "job exists" {
		t.Errorf("Error() = %q, must stay the plain message", err.Error())
	}
	var ce *CommandError
	if !errors.As(err, &ce) {
		t.Fatalf("error %T is not a *CommandError", err)
	}
	if ce.StatusCode != http.StatusBadRequest || ce.ErrorCode != "0xA011000D" || ce.Message != "job exists" {
		t.Errorf("CommandError = %+v", ce)
	}
	if !ce.HasErrorCode("0xa011000d") || ce.HasErrorCode("0xA011000F") {
		t.Errorf("HasErrorCode is wrong for %+v", ce)
	}
	// The same error is still an *HTTPError, so callers of rc.0 keep working.
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusBadRequest {
		t.Errorf("error %T is no longer an *HTTPError with status 400", err)
	}
}

func TestSendRequest_FailedOperationCodes(t *testing.T) {
	err := sendErrorResponse(t, http.StatusBadRequest,
		`{"Message":"bad","FailedOperations":[{"Reason":"r1","ErrorCode":"0xA011000D"},{"Reason":"r2"},"junk"]}`)
	var ce *CommandError
	if !errors.As(err, &ce) {
		t.Fatalf("error %T is not a *CommandError", err)
	}
	if !ce.HasErrorCode("0xA011000D") || len(ce.FailedOperationCodes) != 1 {
		t.Errorf("FailedOperationCodes = %v, want only the one entry that has an ErrorCode", ce.FailedOperationCodes)
	}
	// Message is exactly what Error() says, failed-operation reasons included.
	if ce.Message != err.Error() {
		t.Errorf("CommandError.Message = %q, HTTPError text = %q", ce.Message, err.Error())
	}
}

// A 404 and a gateway status with a JSON body are CommandErrors too; a body without a message makes
// Message follow Error().
func TestSendRequest_CommandErrorForOtherStatuses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantMsg string
	}{
		{"404 with code", http.StatusNotFound, `{"ErrorCode":"0xA0110001","Message":"no such store"}`, "no such store"},
		{"500", http.StatusInternalServerError, `{"ErrorCode":"0xC0000005","Message":"boom"}`, "boom"},
		{"401 with JSON body", http.StatusUnauthorized, `{"ErrorCode":"0x1","Message":"denied"}`, "http 401: denied"},
		{"no message", http.StatusBadRequest, `{"ErrorCode":"0xA011000D"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := sendErrorResponse(t, tc.status, tc.body)
			var ce *CommandError
			if !errors.As(err, &ce) {
				t.Fatalf("error %T (%q) is not a *CommandError", err, err.Error())
			}
			if ce.StatusCode != tc.status {
				t.Errorf("StatusCode = %d, want %d", ce.StatusCode, tc.status)
			}
			if ce.Message != err.Error() {
				t.Errorf("CommandError.Message = %q, Error() = %q: must be the same text", ce.Message, err.Error())
			}
			if tc.wantMsg != "" && err.Error() != tc.wantMsg {
				t.Errorf("Error() = %q, want %q", err.Error(), tc.wantMsg)
			}
			if ce.ErrorCode == "" {
				t.Errorf("ErrorCode is empty, body %s", tc.body)
			}
		})
	}
}

// A body that is not a JSON object (an HTML page from a proxy, an empty body, a JSON array or null) has no
// CommandError, and the HTTPError must not unwrap to a typed-nil error.
func TestSendRequest_NoCommandErrorWithoutJSONObject(t *testing.T) {
	for name, body := range map[string]string{
		"html":  `<html><body>502 Bad Gateway</body></html>`,
		"empty": ``,
		"array": `["a"]`,
		"null":  `null`,
	} {
		t.Run(name, func(t *testing.T) {
			err := sendErrorResponse(t, http.StatusBadGateway, body)
			var ce *CommandError
			if errors.As(err, &ce) {
				t.Errorf("got a CommandError %+v for body %q", ce, body)
			}
			if u := errors.Unwrap(err); u != nil {
				t.Errorf("Unwrap() = %#v, want a plain nil", u)
			}
			var httpErr *HTTPError
			if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusBadGateway {
				t.Errorf("error %T is not an *HTTPError with status 502", err)
			}
		})
	}
}
