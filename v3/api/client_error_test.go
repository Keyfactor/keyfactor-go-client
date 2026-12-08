package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// nginxErrorPage builds an nginx-style HTML error page for the given status,
// the kind of body a reverse proxy or load balancer in front of Command sends
// when it gives up on the upstream. It is deliberately not JSON.
func nginxErrorPage(status int) string {
	text := http.StatusText(status)
	if status == http.StatusGatewayTimeout {
		text = "Gateway Time-out"
	}
	return fmt.Sprintf(
		"<html>\r\n<head><title>%d %s</title></head>\r\n<body>\r\n<center><h1>%d %s</h1></center>\r\n"+
			"<hr><center>nginx/1.25.3</center>\r\n</body>\r\n</html>\r\n",
		status, text, status, text,
	)
}

// newErrorTestClient returns a Client wired to the given httptest TLS server.
func newErrorTestClient(srv *httptest.Server) *Client {
	return &Client{
		AuthClient: &mockAuthConfig{
			serverConfig: newTestServerConfig(srv),
			httpClient:   srv.Client(),
		},
	}
}

// TestSendRequest_SplitHTMLErrorBody_KeepsStatus reproduces the masking bug.
// The proxy declares Content-Length for the whole page but the first 64 bytes
// reach the client before the rest. sendRequest's JSON decoder consumed that
// first chunk and failed on the leading '<'; the httputil.DumpResponse fallback
// then re-read the remaining bytes and failed with "http: ContentLength=N with
// Body length M", and sendRequest returned that error, so the 502/503/504
// status and the body were lost.
func TestSendRequest_SplitHTMLErrorBody_KeepsStatus(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			page := nginxErrorPage(status)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				w.Header().Set("Content-Length", fmt.Sprint(len(page)))
				w.WriteHeader(status)
				w.Write([]byte(page[:64]))
				w.(http.Flusher).Flush()
				time.Sleep(100 * time.Millisecond)
				w.Write([]byte(page[64:]))
			}))
			defer srv.Close()

			c := newErrorTestClient(srv)
			resp, err := c.sendRequest(&request{Method: http.MethodPost, Endpoint: "Enrollment/CSR", Headers: &apiHeaders{}})
			if err == nil {
				t.Fatalf("sendRequest() error = nil, want an error for HTTP %d (resp=%v)", status, resp)
			}
			if resp != nil {
				t.Errorf("sendRequest() returned a response alongside an error")
			}
			if strings.Contains(err.Error(), "ContentLength=") {
				t.Errorf("error exposes the httputil.DumpResponse failure instead of the HTTP status: %q", err.Error())
			}
			if !strings.Contains(err.Error(), fmt.Sprint(status)) {
				t.Errorf("error %q does not carry the HTTP status %d", err.Error(), status)
			}

			var httpErr *HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error %T (%q) is not an *HTTPError", err, err.Error())
			}
			if httpErr.StatusCode != status {
				t.Errorf("HTTPError.StatusCode = %d, want %d", httpErr.StatusCode, status)
			}
			if !strings.Contains(httpErr.Body, "nginx") || !strings.Contains(httpErr.Body, fmt.Sprintf("%d", status)) {
				t.Errorf("HTTPError.Body = %q, want the whole nginx page (both write chunks)", httpErr.Body)
			}
			if httpErr.Method != http.MethodPost || httpErr.Endpoint != "Enrollment/CSR" {
				t.Errorf("HTTPError request = %s %s, want POST Enrollment/CSR", httpErr.Method, httpErr.Endpoint)
			}
		})
	}
}

// TestSendRequest_NonJSONErrorBody_TypedError covers the non-JSON error body
// on every branch of sendRequest (404, 401 and the generic one) with a single
// write, and checks the provider-facing text contract: the legacy
// "<code> - Unknown error connecting to Keyfactor <endpoint>, please check your
// connection." prefix is kept for the 404 and generic branches, because
// provider code classifies on it.
func TestSendRequest_NonJSONErrorBody_TypedError(t *testing.T) {
	cases := []struct {
		status     int
		wantPrefix string
	}{
		{http.StatusBadGateway, "502 - Unknown error connecting to Keyfactor Test/Path, please check your connection."},
		{http.StatusServiceUnavailable, "503 - Unknown error connecting to Keyfactor Test/Path, please check your connection."},
		{http.StatusGatewayTimeout, "504 - Unknown error connecting to Keyfactor Test/Path, please check your connection."},
		{http.StatusInternalServerError, "500 - Unknown error connecting to Keyfactor Test/Path, please check your connection."},
		{http.StatusNotFound, "404 - Unknown error connecting to Keyfactor Test/Path, please check your connection."},
		{http.StatusUnauthorized, "http 401: "},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			page := nginxErrorPage(tc.status)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(tc.status)
				w.Write([]byte(page))
			}))
			defer srv.Close()

			c := newErrorTestClient(srv)
			_, err := c.sendRequest(&request{Method: http.MethodGet, Endpoint: "Test/Path", Headers: &apiHeaders{}})
			if err == nil {
				t.Fatalf("sendRequest() error = nil for HTTP %d", tc.status)
			}
			if !strings.HasPrefix(err.Error(), tc.wantPrefix) {
				t.Errorf("error = %q, want prefix %q", err.Error(), tc.wantPrefix)
			}
			// The page is summarised in the message, without markup.
			if strings.ContainsAny(err.Error(), "<>") {
				t.Errorf("error message contains raw HTML markup: %q", err.Error())
			}

			var httpErr *HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error %T is not an *HTTPError", err)
			}
			if httpErr.StatusCode != tc.status {
				t.Errorf("StatusCode = %d, want %d", httpErr.StatusCode, tc.status)
			}
			if !strings.HasPrefix(httpErr.Status, fmt.Sprint(tc.status)) {
				t.Errorf("Status = %q, want it to start with %d", httpErr.Status, tc.status)
			}
			if httpErr.Body != page {
				t.Errorf("Body = %q, want the full page %q", httpErr.Body, page)
			}
		})
	}
}

// TestSendRequest_EmptyErrorBody covers a proxy answering with a status and no
// body at all.
func TestSendRequest_EmptyErrorBody(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGatewayTimeout)
	}))
	defer srv.Close()

	_, err := newErrorTestClient(srv).sendRequest(
		&request{Method: http.MethodGet, Endpoint: "Test/Path", Headers: &apiHeaders{}},
	)
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error %T (%v) is not an *HTTPError", err, err)
	}
	if httpErr.StatusCode != http.StatusGatewayTimeout || httpErr.Body != "" {
		t.Errorf("got status %d body %q, want 504 and an empty body", httpErr.StatusCode, httpErr.Body)
	}
	if !strings.HasPrefix(err.Error(), "504 - Unknown error connecting to Keyfactor Test/Path") {
		t.Errorf("error = %q", err.Error())
	}
}

// TestSendRequest_LargeErrorBody_Truncated checks the stored body is bounded
// and flagged, and the message stays short.
func TestSendRequest_LargeErrorBody_Truncated(t *testing.T) {
	big := strings.Repeat("x", 100_000)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte(big))
	}))
	defer srv.Close()

	_, err := newErrorTestClient(srv).sendRequest(
		&request{Method: http.MethodGet, Endpoint: "Test/Path", Headers: &apiHeaders{}},
	)
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error %T (%v) is not an *HTTPError", err, err)
	}
	if len(httpErr.Body) > maxHTTPErrorBodyBytes+len(truncatedMarker) {
		t.Errorf("Body is %d bytes, want it capped near %d", len(httpErr.Body), maxHTTPErrorBodyBytes)
	}
	if !httpErr.BodyTruncated || !strings.HasSuffix(httpErr.Body, truncatedMarker) {
		t.Errorf("Body not flagged as truncated (BodyTruncated=%v)", httpErr.BodyTruncated)
	}
	if len(err.Error()) > 500 {
		t.Errorf("error message is %d bytes, want a short summary", len(err.Error()))
	}
}

// TestSendRequest_JSONErrorBody_MessagesUnchanged pins the text of errors for
// JSON error bodies, which callers (and this provider's classifiers) match on.
// The errors are now also *HTTPError so the status code is available.
func TestSendRequest_JSONErrorBody_MessagesUnchanged(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		wantMsg string
	}{
		{"400 message", http.StatusBadRequest, `{"Message":"Template 'x' is not valid"}`, "Template 'x' is not valid"},
		{"404 message", http.StatusNotFound, `{"Message":"Certificate store with id 'abc' does not exist."}`, "Certificate store with id 'abc' does not exist."},
		{"404 no message", http.StatusNotFound, `{}`, "<nil>"},
		{
			"failed operations", http.StatusBadRequest,
			`{"Message":"Bad","FailedOperations":[{"Reason":"r1"},{"Reason":"r2"}]}`,
			"Bad. r1, r2Bad",
		},
		{"500 message", http.StatusInternalServerError, `{"Message":"boom"}`, "boom"},
		{"gateway status with JSON body", http.StatusGatewayTimeout, `{"Message":"upstream slow"}`, "upstream slow"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			_, err := newErrorTestClient(srv).sendRequest(
				&request{Method: http.MethodGet, Endpoint: "Test/Path", Headers: &apiHeaders{}},
			)
			if err == nil || err.Error() != tc.wantMsg {
				t.Fatalf("error = %v, want %q", err, tc.wantMsg)
			}
			var httpErr *HTTPError
			if !errors.As(err, &httpErr) || httpErr.StatusCode != tc.status {
				t.Fatalf("error %T is not an *HTTPError with status %d", err, tc.status)
			}
			if httpErr.Body != tc.body {
				t.Errorf("Body = %q, want %q", httpErr.Body, tc.body)
			}
		})
	}
}

// TestSendRequest_MalformedFailedOperations_NoPanic: a "FailedOperations"
// value that is not the expected array of objects used to panic on a type
// assertion.
func TestSendRequest_MalformedFailedOperations_NoPanic(t *testing.T) {
	for name, body := range map[string]string{
		"not an array":    `{"Message":"m","FailedOperations":"oops"}`,
		"not an object":   `{"Message":"m","FailedOperations":["oops"]}`,
		"no reason field": `{"Message":"m","FailedOperations":[{}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(body))
			}))
			defer srv.Close()

			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("sendRequest panicked: %v", r)
				}
			}()
			_, err := newErrorTestClient(srv).sendRequest(
				&request{Method: http.MethodGet, Endpoint: "Test/Path", Headers: &apiHeaders{}},
			)
			if err == nil || !strings.Contains(err.Error(), "m") {
				t.Fatalf("error = %v, want one containing the message", err)
			}
		})
	}
}

// TestSendRequest_SuccessBodyStillReadable: the error-path body handling must
// not consume or close the body of a successful response.
func TestSendRequest_SuccessBodyStillReadable(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	resp, err := newErrorTestClient(srv).sendRequest(
		&request{Method: http.MethodGet, Endpoint: "Test/Path", Headers: &apiHeaders{}},
	)
	if err != nil {
		t.Fatalf("sendRequest() error = %v", err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 64)
	n, _ := resp.Body.Read(buf)
	if string(buf[:n]) != `{"ok":true}` {
		t.Errorf("body = %q", buf[:n])
	}
}

// TestHTTPError_ErrorsAs checks the type survives wrapping with %w, which is
// how callers add context.
func TestHTTPError_ErrorsAs(t *testing.T) {
	inner := &HTTPError{StatusCode: http.StatusGatewayTimeout, Status: "504 Gateway Time-out"}
	wrapped := fmt.Errorf("enrolling: %w", inner)
	var got *HTTPError
	if !errors.As(wrapped, &got) || got.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("errors.As failed to find the *HTTPError through a wrapper")
	}
}

// TestHTTPError_StatusCodeInterface: the status is also reachable through an
// interface, for callers that must not import the concrete type.
func TestHTTPError_StatusCodeInterface(t *testing.T) {
	wrapped := fmt.Errorf("enrolling: %w", &HTTPError{StatusCode: http.StatusGatewayTimeout})
	var sc interface{ HTTPStatusCode() int }
	if !errors.As(wrapped, &sc) || sc.HTTPStatusCode() != http.StatusGatewayTimeout {
		t.Fatalf("errors.As failed to find an HTTPStatusCode() error through a wrapper")
	}
}
