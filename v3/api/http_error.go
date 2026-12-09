package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// maxHTTPErrorReadBytes bounds how much of an error response body sendRequest reads. An error body
	// is a short JSON document or a proxy's HTML page; anything beyond this is not worth buffering.
	maxHTTPErrorReadBytes = 1 << 20

	// maxHTTPErrorBodyBytes bounds the body kept on an HTTPError.
	maxHTTPErrorBodyBytes = 2048

	// maxHTTPErrorSnippetRunes bounds the body excerpt included in an HTTPError's message.
	maxHTTPErrorSnippetRunes = 200

	truncatedMarker = "...[truncated]"
)

// HTTPError is the error sendRequest returns for any response whose status is not 200 or 204. It carries
// the status code so callers can tell a rejection (400, 403, 404, ...) from a gateway or proxy failure
// (502, 503, 504) that says nothing about whether Command acted on the request. Use errors.As:
//
//	var httpErr *api.HTTPError
//	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusGatewayTimeout { ... }
//
// The text of Error() is stable for callers that match on it:
//   - Command's JSON error documents ({"Message": ..., "FailedOperations": [...]}) produce the same
//     message as before the type existed.
//   - A body that is not a JSON object (an nginx or load balancer HTML page, an empty body) produces
//     "<code> - Unknown error connecting to Keyfactor <endpoint>, please check your connection." followed by
//     a short, markup-free excerpt of the body.
//   - A 401 produces "http 401: <detail>".
//
// When the body is a JSON object, the error also unwraps to a *CommandError that carries Command's error
// codes (see CommandError), so errors.As finds either type in the same error.
type HTTPError struct {
	// Method and Endpoint identify the request. Endpoint is relative to the API path, as passed to the client.
	Method   string
	Endpoint string

	// StatusCode and Status are the response's status code and status line ("504 Gateway Time-out").
	StatusCode int
	Status     string

	// Body is the response body, capped at maxHTTPErrorBodyBytes (BodyTruncated reports a cut). It is the
	// raw body whether or not it is JSON.
	Body          string
	BodyTruncated bool

	// msg is the message for a JSON error body or a 401; empty for a non-JSON body.
	msg string

	// cmd is the decoded Command error document; nil unless the body is a JSON object.
	cmd *CommandError
}

// Unwrap returns the *CommandError decoded from a JSON error body, or nil when the body is not a JSON
// object. It makes errors.As(err, &commandErr) work on an error returned by the client.
func (e *HTTPError) Unwrap() error {
	if e.cmd == nil {
		return nil // an untyped nil: a nil *CommandError in an error interface would not compare equal to nil
	}
	return e.cmd
}

// HTTPStatusCode returns StatusCode. It lets a caller test for a status through an interface,
//
//	var sc interface{ HTTPStatusCode() int }
//	if errors.As(err, &sc) { ... sc.HTTPStatusCode() ... }
//
// without importing this concrete type, which a caller that must also build against earlier releases
// of this module (where HTTPError does not exist) cannot do.
func (e *HTTPError) HTTPStatusCode() int { return e.StatusCode }

// Error implements error.
func (e *HTTPError) Error() string {
	if e.msg != "" {
		return e.msg
	}
	base := fmt.Sprintf(
		"%d - Unknown error connecting to Keyfactor %s, please check your connection.", e.StatusCode, e.Endpoint,
	)
	if snippet := bodySnippet(e.Body); snippet != "" {
		return fmt.Sprintf("%s Response: %s", base, snippet)
	}
	if e.Status != "" {
		return fmt.Sprintf("%s Response: %s", base, e.Status)
	}
	return base
}

var (
	htmlTagPattern    = regexp.MustCompile(`<[^>]*>`)
	whitespacePattern = regexp.MustCompile(`\s+`)
)

// bodySnippet reduces an error body to a short single-line excerpt for an error message: HTML tags and
// repeated whitespace removed, cut at maxHTTPErrorSnippetRunes.
func bodySnippet(body string) string {
	s := strings.TrimSuffix(body, truncatedMarker)
	s = htmlTagPattern.ReplaceAllString(s, " ")
	s = strings.TrimSpace(whitespacePattern.ReplaceAllString(s, " "))
	if utf8.RuneCountInString(s) > maxHTTPErrorSnippetRunes {
		r := []rune(s)
		s = string(r[:maxHTTPErrorSnippetRunes]) + "..."
	}
	return s
}

// truncateErrorBody caps body at maxHTTPErrorBodyBytes without splitting a UTF-8 sequence.
func truncateErrorBody(body []byte) (string, bool) {
	if len(body) <= maxHTTPErrorBodyBytes {
		return string(body), false
	}
	cut := maxHTTPErrorBodyBytes
	for cut > 0 && !utf8.RuneStart(body[cut]) {
		cut--
	}
	return string(body[:cut]) + truncatedMarker, true
}

// newHTTPError builds the error for a non-success response whose body has already been read once. It
// decodes body as a JSON object only to extract Command's error message; when that fails it keeps the
// status and the (truncated) body instead of failing.
func newHTTPError(method, endpoint string, resp *http.Response, body []byte) *HTTPError {
	stored, truncated := truncateErrorBody(body)
	httpErr := &HTTPError{
		Method:        method,
		Endpoint:      endpoint,
		StatusCode:    resp.StatusCode,
		Status:        resp.Status,
		Body:          stored,
		BodyTruncated: truncated,
	}

	var doc map[string]interface{}
	jsonErr := json.NewDecoder(bytes.NewReader(body)).Decode(&doc)

	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		// IIS and OAuth failures usually have no body; the status line is then the whole message.
		detail := resp.Status
		if jsonErr == nil {
			if m, ok := doc["Message"]; ok {
				detail = fmt.Sprintf("%v", m)
			}
		} else if snippet := bodySnippet(stored); snippet != "" {
			detail = snippet
		}
		httpErr.msg = fmt.Sprintf("http %d: %s", resp.StatusCode, detail)
	case jsonErr != nil:
		// Not a JSON object: leave msg empty so Error() reports the status and a body excerpt.
	case resp.StatusCode == http.StatusNotFound:
		httpErr.msg = fmt.Sprintf("%v", doc["Message"])
	default:
		httpErr.msg = jsonErrorMessage(doc)
	}
	if jsonErr == nil && doc != nil {
		// The message is taken from Error() so the two errors always read the same, including when the body
		// had no message and Error() falls back to the status line.
		httpErr.cmd = newCommandError(resp.StatusCode, httpErr.Error(), doc)
	}
	return httpErr
}

// jsonErrorMessage builds the message for a JSON error document: the "FailedOperations" reasons, if any,
// followed by "Message". The concatenation is unchanged from before HTTPError existed.
func jsonErrorMessage(doc map[string]interface{}) string {
	var msg string
	if ops, ok := doc["FailedOperations"]; ok {
		var reasons []string
		if list, isList := ops.([]interface{}); isList {
			for _, op := range list {
				if m, isMap := op.(map[string]interface{}); isMap {
					reasons = append(reasons, fmt.Sprintf("%v", m["Reason"]))
				}
			}
		}
		msg += fmt.Sprintf("%v. %s", doc["Message"], strings.Join(reasons, ", "))
	}
	if m, ok := doc["Message"]; ok {
		msg += fmt.Sprintf("%v", m)
	}
	return msg
}
