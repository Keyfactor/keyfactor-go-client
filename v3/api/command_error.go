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
	"fmt"
	"strings"
)

// CommandError carries the error codes of an HTTP error response whose body is the usual Keyfactor Command
// JSON error object ({"ErrorCode": "0x...", "Message": "...", "FailedOperations": [...]}). The client
// returns it wrapped in the *HTTPError for the response, so find it with errors.As:
//
//	var ce *api.CommandError
//	if errors.As(err, &ce) && ce.HasErrorCode("0xA011000D") { ... }
//
// Error() returns exactly the text of the *HTTPError (the Message, preceded by the failed-operation reasons
// when there are any), so callers that match on the message are unaffected; callers that need to tell one
// Command failure from another can compare ErrorCode instead of matching text. A response whose body is
// not a JSON object (a proxy's HTML page, an empty body) has no CommandError.
type CommandError struct {
	// StatusCode is the HTTP status of the response.
	StatusCode int
	// Message is the text returned by Error().
	Message string
	// ErrorCode is the top-level "ErrorCode" of the response body (for example "0xA011000D"), or "".
	ErrorCode string
	// FailedOperationCodes are the "ErrorCode" values of the body's "FailedOperations" entries, if any.
	FailedOperationCodes []string
}

// Error returns the message, unchanged from what the client returned before CommandError existed.
func (e *CommandError) Error() string { return e.Message }

// HasErrorCode reports whether the response carried code (compared case-insensitively) as its top-level
// error code or as the error code of any failed operation.
func (e *CommandError) HasErrorCode(code string) bool {
	if e == nil || code == "" {
		return false
	}
	if strings.EqualFold(e.ErrorCode, code) {
		return true
	}
	for _, c := range e.FailedOperationCodes {
		if strings.EqualFold(c, code) {
			return true
		}
	}
	return false
}

// newCommandError builds a CommandError from the decoded JSON error body. A nil body yields a CommandError
// with no codes.
func newCommandError(statusCode int, message string, body map[string]interface{}) *CommandError {
	e := &CommandError{StatusCode: statusCode, Message: message}
	if v, ok := body["ErrorCode"]; ok && v != nil {
		e.ErrorCode = fmt.Sprintf("%v", v)
	}
	if ops, ok := body["FailedOperations"].([]interface{}); ok {
		for _, op := range ops {
			if m, ok := op.(map[string]interface{}); ok {
				if v, ok := m["ErrorCode"]; ok && v != nil {
					e.FailedOperationCodes = append(e.FailedOperationCodes, fmt.Sprintf("%v", v))
				}
			}
		}
	}
	return e
}
