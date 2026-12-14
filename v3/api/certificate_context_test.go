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
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// certificateContextListBody is a JSON array of certificates. GetCertificateContext
// first decodes the response as a single object, so an array makes that decode fail
// and sends it down the "re-request and decode as a list" path.
const certificateContextListBody = `[
	{"Id": 1, "Thumbprint": "AAAA", "CertRequestId": 11, "ImportDate": "2024-01-01T00:00:00Z"},
	{"Id": 2, "Thumbprint": "BBBB", "CertRequestId": 22, "ImportDate": "2025-06-01T00:00:00Z"},
	{"Id": 3, "Thumbprint": "CCCC", "CertRequestId": 33, "ImportDate": "2023-01-01T00:00:00Z"}
]`

// TestGetCertificateContext_RetryError_ReturnsError covers the list-decode retry in
// GetCertificateContext. The first request returns a JSON array (which cannot decode
// into a single GetCertificateResponse), so the request is sent a second time. Before
// the fix the second request's error was discarded (`lResp, _ := c.sendRequest(...)`)
// and lResp.Body was dereferenced on a nil *http.Response, panicking the caller.
// The retry failing must surface as an error instead.
func TestGetCertificateContext_RetryError_ReturnsError(t *testing.T) {
	cases := []struct {
		name   string
		second func(w http.ResponseWriter, r *http.Request)
	}{
		{
			name: "retry gets an HTTP error status",
			second: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"Message":"boom"}`))
			},
		},
		{
			name: "retry hits a transport error",
			second: func(w http.ResponseWriter, r *http.Request) {
				// Drop the connection without writing a response, so the client's
				// Do() returns an error and sendRequest returns (nil, err).
				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Error("response writer does not support hijacking")
					return
				}
				conn, _, err := hj.Hijack()
				if err != nil {
					t.Errorf("hijack: %v", err)
					return
				}
				_ = conn.Close()
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if atomic.AddInt32(&calls, 1) == 1 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(certificateContextListBody))
					return
				}
				tc.second(w, r)
			}))
			defer server.Close()

			client := newTestClient(server)

			var (
				cert *GetCertificateResponse
				err  error
			)
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("GetCertificateContext panicked instead of returning the retry error: %v", r)
					}
				}()
				cert, err = client.GetCertificateContext(&GetCertificateContextArgs{Thumbprint: "BBBB"})
			}()

			if err == nil {
				t.Fatalf("expected an error when the retry request fails, got nil (cert=%+v)", cert)
			}
			if cert != nil {
				t.Errorf("expected a nil certificate alongside the error, got %+v", cert)
			}
			// At least the initial request plus the list retry reached the server. Not an
			// exact count: when the retry's connection is dropped, net/http itself
			// transparently re-sends an idempotent GET on a reused connection.
			if got := atomic.LoadInt32(&calls); got < 2 {
				t.Errorf("server saw %d requests, want at least 2 (initial request + one retry)", got)
			}
		})
	}
}

// TestGetCertificateContext_ListRetry_SelectionUnchanged guards the behavior the retry
// fix must not alter: when the retry succeeds, a thumbprint or request id match wins,
// and otherwise the certificate with the newest ImportDate is returned.
func TestGetCertificateContext_ListRetry_SelectionUnchanged(t *testing.T) {
	cases := []struct {
		name   string
		args   GetCertificateContextArgs
		wantId int
	}{
		{name: "thumbprint match", args: GetCertificateContextArgs{Thumbprint: "CCCC"}, wantId: 3},
		{name: "request id match", args: GetCertificateContextArgs{RequestId: 11}, wantId: 1},
		{name: "no match returns newest ImportDate", args: GetCertificateContextArgs{CommonName: "example.com"}, wantId: 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&calls, 1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(certificateContextListBody))
			}))
			defer server.Close()

			client := newTestClient(server)
			args := tc.args
			cert, err := client.GetCertificateContext(&args)
			if err != nil {
				t.Fatalf("GetCertificateContext: %v", err)
			}
			if cert == nil {
				t.Fatal("certificate is nil")
			}
			if cert.Id != tc.wantId {
				t.Errorf("certificate Id = %d, want %d", cert.Id, tc.wantId)
			}
			if got := atomic.LoadInt32(&calls); got != 2 {
				t.Errorf("server saw %d requests, want 2 (initial request + one retry)", got)
			}
		})
	}
}
