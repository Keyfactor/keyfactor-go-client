// Copyright 2026 Keyfactor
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
	"testing"
)

// TestRecoverCertificate_EmptyPFXReturnsErrorWithoutPanic is a regression
// test for a nil-pointer panic: in the PFX/JKS branch of RecoverCertificate,
// an empty `PFX` field in an otherwise successful (200) response was logged
// via err.Error(), but err is nil at that point because the JSON decode
// succeeded. The function must instead return its "pfx field in response is
// empty" error.
func TestRecoverCertificate_EmptyPFXReturnsErrorWithoutPanic(t *testing.T) {
	for _, format := range []string{"PFX", "pfx", "pkcs12", "p12", "jks", "JKS", ""} {
		t.Run("format="+format, func(t *testing.T) {
			var gotPath string
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"PFX":""}`))
			}))
			defer srv.Close()

			c := newTestClient(srv)

			var (
				pfx *string
				err error
			)
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("RecoverCertificate panicked on an empty PFX response: %v", r)
					}
				}()
				_, _, _, pfx, err = c.RecoverCertificate(123, "", "", "", "test-password", 0, format)
			}()

			if gotPath != "/KeyfactorAPI/Certificates/Recover" {
				t.Errorf("expected request to /KeyfactorAPI/Certificates/Recover, got %q", gotPath)
			}
			if err == nil {
				t.Fatal("expected an error for an empty PFX field, got nil")
			}
			if err.Error() != "pfx field in response is empty" {
				t.Errorf("unexpected error: %v", err)
			}
			if pfx == nil || *pfx != "" {
				t.Errorf("expected a non-nil pointer to the empty PFX string, got %v", pfx)
			}
		})
	}
}
