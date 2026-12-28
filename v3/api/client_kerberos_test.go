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
	"bytes"
	"context"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Keyfactor/keyfactor-auth-client-go/auth_providers"
	"github.com/jcmturner/gokrb5/v8/iana/etypeID"
	"github.com/jcmturner/gokrb5/v8/iana/nametype"
	"github.com/jcmturner/gokrb5/v8/keytab"
	"github.com/jcmturner/gokrb5/v8/messages"
	"github.com/jcmturner/gokrb5/v8/spnego"
	"github.com/jcmturner/gokrb5/v8/types"
)

// Every test in this file runs offline. Where a KDC address is needed it is a
// closed or counting localhost port, and the Command server is an httptest
// server. The Kerberos tickets in the ccache test are made by the test with
// gokrb5 and a throwaway in-memory keytab, for a made-up realm.

const testKrbRealm = "TEST.GOKRB5"

// isolateKerberosEnv removes every environment variable that
// CommandAuthConfigKerberos.ValidateAuthConfig() (and the embedded
// CommandAuthConfig) would fall back to, and points the Command config file
// at a path that does not exist, so a developer's shell or
// ~/.keyfactor/command_config.json can't fill in or override test values.
func isolateKerberosEnv(t *testing.T) {
	t.Helper()
	isolateKeyfactorEnv(
		t,
		auth_providers.EnvKeyfactorHostName,
		auth_providers.EnvKeyfactorPort,
		auth_providers.EnvKeyfactorAPIPath,
		auth_providers.EnvKeyfactorClientTimeout,
		auth_providers.EnvKeyfactorCACert,
		auth_providers.EnvKeyfactorSkipVerify,
		auth_providers.EnvKeyfactorKrbUsername,
		auth_providers.EnvKeyfactorKrbPassword,
		auth_providers.EnvKeyfactorKrbRealm,
		auth_providers.EnvKeyfactorKrbKeytab,
		auth_providers.EnvKeyfactorKrbConfig,
		auth_providers.EnvKeyfactorKrbCCache,
		auth_providers.EnvKeyfactorKrbSPN,
		auth_providers.EnvKeyfactorKrbDisablePAFXFast,
	)
	t.Setenv(auth_providers.EnvKeyfactorConfigFile, filepath.Join(t.TempDir(), "no-command-config.json"))
}

// writeKrb5Conf writes a krb5.conf whose only KDC for realm is kdcAddr. It
// turns off DNS lookups and forces TCP (udp_preference_limit = 1), so every
// KDC attempt is a TCP connect to kdcAddr and nothing else.
func writeKrb5Conf(t *testing.T, realm, kdcAddr string) string {
	t.Helper()
	conf := fmt.Sprintf(`[libdefaults]
  default_realm = %[1]s
  dns_lookup_kdc = false
  dns_lookup_realm = false
  udp_preference_limit = 1

[realms]
  %[1]s = {
    kdc = %[2]s
  }
`, realm, kdcAddr)
	p := filepath.Join(t.TempDir(), "krb5.conf")
	if err := os.WriteFile(p, []byte(conf), 0o600); err != nil {
		t.Fatalf("failed to write krb5.conf: %v", err)
	}
	return p
}

// closedTCPAddr returns a localhost address that nothing listens on: it binds
// an ephemeral port and closes it straight away.
func closedTCPAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to reserve a localhost port: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("failed to close reserved port: %v", err)
	}
	return addr
}

// countingKDC listens on localhost and counts the connections it accepts,
// closing each one without answering. Pointing krb5.conf at it shows whether
// the client tried to reach a KDC at all.
func countingKDC(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen for fake KDC: %v", err)
	}
	var count atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, aErr := l.Accept()
			if aErr != nil {
				return
			}
			count.Add(1)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		<-done
	})
	return l.Addr().String(), &count
}

// countingCommandServer is a fake Command server that counts the requests it
// receives and always answers Status/Endpoints-style 200 JSON.
func countingCommandServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var count atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`["endpoint1"]`))
	}))
	t.Cleanup(srv.Close)
	return srv, &count
}

// testCCacheEntry is one credential for writeTestCCache.
type testCCacheEntry struct {
	ticket     messages.Ticket
	sessionKey types.EncryptionKey
	start      time.Time
	end        time.Time
}

// writeTestCCache writes an MIT credential cache (file format version 4, as
// parsed by gokrb5's credentials.CCache.Unmarshal) with client as the default
// principal and one credential per entry. gokrb5 has no ccache writer, so the
// test writes the documented binary layout itself:
// https://web.mit.edu/kerberos/krb5-latest/doc/formats/ccache_file_format.html
func writeTestCCache(t *testing.T, client types.PrincipalName, realm string, entries []testCCacheEntry) string {
	t.Helper()
	var b bytes.Buffer
	be := binary.BigEndian
	w16 := func(v uint16) { _ = binary.Write(&b, be, v) }
	w32 := func(v uint32) { _ = binary.Write(&b, be, v) }
	wData := func(d []byte) {
		w32(uint32(len(d)))
		b.Write(d)
	}
	wPrincipal := func(p types.PrincipalName, r string) {
		w32(uint32(p.NameType))
		w32(uint32(len(p.NameString)))
		wData([]byte(r))
		for _, c := range p.NameString {
			wData([]byte(c))
		}
	}

	b.Write([]byte{5, 4}) // file format version 0x0504
	w16(0)                // header length: no header fields
	wPrincipal(client, realm)
	for _, e := range entries {
		tb, err := e.ticket.Marshal()
		if err != nil {
			t.Fatalf("failed to marshal ticket for %s: %v", e.ticket.SName.PrincipalNameString(), err)
		}
		wPrincipal(client, realm)
		wPrincipal(e.ticket.SName, e.ticket.Realm)
		w16(uint16(e.sessionKey.KeyType))
		wData(e.sessionKey.KeyValue)
		w32(uint32(e.start.Unix())) // authtime
		w32(uint32(e.start.Unix())) // starttime
		w32(uint32(e.end.Unix()))   // endtime
		w32(uint32(e.end.Unix()))   // renew_till
		b.WriteByte(0)              // is_skey
		w32(0)                      // ticket flags
		w32(0)                      // address count
		w32(0)                      // authdata count
		wData(tb)                   // ticket
		wData(nil)                  // second ticket
	}

	p := filepath.Join(t.TempDir(), "krb5cc_test")
	if err := os.WriteFile(p, b.Bytes(), 0o600); err != nil {
		t.Fatalf("failed to write ccache: %v", err)
	}
	return p
}

// newTestTicket issues a ticket for sname, encrypted with sname's key from kt,
// the way a KDC would. It returns the ticket and its session key.
func newTestTicket(
	t *testing.T,
	kt *keytab.Keytab,
	client, sname types.PrincipalName,
	start, end time.Time,
) (messages.Ticket, types.EncryptionKey) {
	t.Helper()
	tkt, key, err := messages.NewTicket(
		client, testKrbRealm,
		sname, testKrbRealm,
		types.NewKrbFlags(),
		kt,
		etypeID.AES256_CTS_HMAC_SHA1_96,
		1,
		start, start, end, end,
	)
	if err != nil {
		t.Fatalf("failed to create test ticket for %s: %v", sname.PrincipalNameString(), err)
	}
	return tkt, key
}

// TestNewKerberosAuthConfig_MapsEveryServerField checks the Server ->
// CommandAuthConfigKerberos mapping field by field, and that GetServerConfig()
// gives the same Server back. No network and no environment are involved:
// the builder methods don't read either.
func TestNewKerberosAuthConfig_MapsEveryServerField(t *testing.T) {
	cfg := &auth_providers.Server{
		Host:           "command.example.test",
		Port:           8443,
		APIPath:        "CustomAPI",
		CACertPath:     "/etc/ssl/command-ca.pem",
		SkipTLSVerify:  true,
		ClientTimeout:  123,
		Username:       "svc-terraform",
		Password:       "test-only-password",
		Domain:         "EXAMPLE",
		KerberosRealm:  "example.test",
		KerberosKeytab: "/etc/keytabs/svc-terraform.keytab",
		KerberosConfig: "/etc/custom-krb5.conf",
		KerberosCCache: "/tmp/krb5cc_svc",
		KerberosSPN:    "HTTP/command.example.test",
	}
	if got := cfg.GetAuthType(); got != "kerberos" {
		t.Fatalf("GetAuthType() = %q, want %q", got, "kerberos")
	}

	base := auth_providers.CommandAuthConfig{
		CommandHostName:   cfg.Host,
		CommandPort:       cfg.Port,
		CommandAPIPath:    cfg.APIPath,
		CommandCACert:     cfg.CACertPath,
		SkipVerify:        cfg.SkipTLSVerify,
		HttpClientTimeout: cfg.ClientTimeout,
	}
	k := newKerberosAuthConfig(cfg, base)

	checks := []struct {
		field string
		got   interface{}
		want  interface{}
	}{
		{"CommandHostName", k.CommandHostName, cfg.Host},
		{"CommandPort", k.CommandPort, cfg.Port},
		{"CommandAPIPath", k.CommandAPIPath, cfg.APIPath},
		{"CommandCACert", k.CommandCACert, cfg.CACertPath},
		{"SkipVerify", k.SkipVerify, cfg.SkipTLSVerify},
		{"HttpClientTimeout", k.HttpClientTimeout, cfg.ClientTimeout},
		{"Username", k.Username, cfg.Username},
		{"Password", k.Password, cfg.Password},
		// WithRealm upper-cases, the same as Server.GetKerberosClientConfig().
		{"Realm", k.Realm, "EXAMPLE.TEST"},
		{"KeytabPath", k.KeytabPath, cfg.KerberosKeytab},
		{"ConfigPath", k.ConfigPath, cfg.KerberosConfig},
		{"CCachePath", k.CCachePath, cfg.KerberosCCache},
		{"SPN", k.SPN, cfg.KerberosSPN},
		// Server has no PA-FX-FAST field; only the env var can turn it on.
		{"DisablePAFXFast", k.DisablePAFXFast, false},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %#v, want %#v", c.field, c.got, c.want)
		}
	}

	// Round trip: what the Kerberos config reports back must describe the
	// same server and credentials, and must still dispatch as Kerberos.
	rt := k.GetServerConfig()
	rtChecks := []struct {
		field string
		got   interface{}
		want  interface{}
	}{
		{"Host", rt.Host, cfg.Host},
		{"Port", rt.Port, cfg.Port},
		{"APIPath", rt.APIPath, cfg.APIPath},
		{"CACertPath", rt.CACertPath, cfg.CACertPath},
		{"SkipTLSVerify", rt.SkipTLSVerify, cfg.SkipTLSVerify},
		{"ClientTimeout", rt.ClientTimeout, cfg.ClientTimeout},
		{"Username", rt.Username, cfg.Username},
		{"Password", rt.Password, cfg.Password},
		{"KerberosRealm", rt.KerberosRealm, "EXAMPLE.TEST"},
		{"KerberosKeytab", rt.KerberosKeytab, cfg.KerberosKeytab},
		{"KerberosConfig", rt.KerberosConfig, cfg.KerberosConfig},
		{"KerberosCCache", rt.KerberosCCache, cfg.KerberosCCache},
		{"KerberosSPN", rt.KerberosSPN, cfg.KerberosSPN},
		{"AuthType", rt.AuthType, "kerberos"},
		{"GetAuthType()", rt.GetAuthType(), "kerberos"},
	}
	for _, c := range rtChecks {
		if c.got != c.want {
			t.Errorf("GetServerConfig().%s = %#v, want %#v", c.field, c.got, c.want)
		}
	}
}

// TestNewKeyfactorClient_Kerberos_DispatchesToKerberosAuthenticator is the
// regression test for the bug: before the fix, every Kerberos Server config
// failed with "unsupported auth type or authentication cfg: 'kerberos'".
// Here the krb5.conf path doesn't exist, so the Kerberos authenticator fails
// its own validation before any network I/O. The error has to come from
// the Kerberos code, and Command must not be contacted.
func TestNewKeyfactorClient_Kerberos_DispatchesToKerberosAuthenticator(t *testing.T) {
	isolateKerberosEnv(t)
	srv, commandRequests := countingCommandServer(t)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("failed to parse test server URL: %v", err)
	}
	missingConf := filepath.Join(t.TempDir(), "missing-krb5.conf")

	cfg := &auth_providers.Server{
		Host:           u.Host,
		APIPath:        "KeyfactorAPI",
		SkipTLSVerify:  true,
		Username:       "alice",
		Password:       "test-only-password",
		KerberosRealm:  testKrbRealm,
		KerberosConfig: missingConf,
	}

	ctx := context.Background()
	client, err := NewKeyfactorClient(cfg, &ctx)
	if err == nil {
		t.Fatalf("expected an error for a missing krb5.conf, got client %+v", client)
	}
	if client != nil {
		t.Errorf("expected a nil client on error, got %+v", client)
	}
	msg := err.Error()
	if strings.Contains(msg, "unsupported auth type") {
		t.Fatalf("Kerberos config was not dispatched to the Kerberos authenticator: %v", err)
	}
	for _, want := range []string{
		"kerberos authentication failed",
		"Kerberos config file not found at " + missingConf,
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
	if n := commandRequests.Load(); n != 0 {
		t.Errorf("expected no Command requests before Kerberos validation passed, got %d", n)
	}
}

// TestNewKeyfactorClient_Kerberos_UnreachableKDC shows that password and
// keytab credentials contact the KDC while the client is being built, and
// that an unreachable KDC gives back the library's Kerberos login error.
// Command is never contacted.
func TestNewKeyfactorClient_Kerberos_UnreachableKDC(t *testing.T) {
	tests := []struct {
		name      string
		configure func(t *testing.T, cfg *auth_providers.Server)
	}{
		{
			name: "password",
			configure: func(t *testing.T, cfg *auth_providers.Server) {
				cfg.Password = "test-only-password"
			},
		},
		{
			name: "keytab",
			configure: func(t *testing.T, cfg *auth_providers.Server) {
				kt := keytab.New()
				if err := kt.AddEntry(
					"alice", testKrbRealm, "test-only-password", time.Now(), 1, etypeID.AES256_CTS_HMAC_SHA1_96,
				); err != nil {
					t.Fatalf("failed to add keytab entry: %v", err)
				}
				b, err := kt.Marshal()
				if err != nil {
					t.Fatalf("failed to marshal keytab: %v", err)
				}
				p := filepath.Join(t.TempDir(), "alice.keytab")
				if err := os.WriteFile(p, b, 0o600); err != nil {
					t.Fatalf("failed to write keytab: %v", err)
				}
				cfg.KerberosKeytab = p
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isolateKerberosEnv(t)
			srv, commandRequests := countingCommandServer(t)
			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatalf("failed to parse test server URL: %v", err)
			}
			kdcAddr := closedTCPAddr(t)

			cfg := &auth_providers.Server{
				Host:          u.Host,
				APIPath:       "KeyfactorAPI",
				SkipTLSVerify: true,
				Username:      "alice",
				// Lower case on purpose: the realm must be upper-cased to match
				// krb5.conf, or gokrb5 reports "no KDCs defined" instead of
				// trying the KDC.
				KerberosRealm:  strings.ToLower(testKrbRealm),
				KerberosConfig: writeKrb5Conf(t, testKrbRealm, kdcAddr),
			}
			tc.configure(t, cfg)

			ctx := context.Background()
			start := time.Now()
			client, err := NewKeyfactorClient(cfg, &ctx)
			elapsed := time.Since(start)
			if err == nil {
				t.Fatalf("expected a Kerberos login error for an unreachable KDC, got client %+v", client)
			}
			msg := err.Error()
			if strings.Contains(msg, "unsupported auth type") {
				t.Fatalf("Kerberos config was not dispatched to the Kerberos authenticator: %v", err)
			}
			for _, want := range []string{
				"kerberos authentication failed",
				"failed to login to Kerberos",
				kdcAddr,
			} {
				if !strings.Contains(msg, want) {
					t.Errorf("error %q does not contain %q", msg, want)
				}
			}
			if n := commandRequests.Load(); n != 0 {
				t.Errorf("expected no Command requests when the KDC login fails, got %d", n)
			}
			t.Logf("unreachable KDC failed after %s: %v", elapsed, err)
		})
	}
}

// TestNewKeyfactorClient_Kerberos_CCacheSendsNegotiate is an offline
// end-to-end test of the Kerberos branch:
//
//   - The test plays the KDC: it issues a TGT and a service ticket for a
//     made-up SPN with gokrb5 and writes them to a ccache file.
//   - The fake Command server is wrapped in gokrb5's server-side SPNEGO
//     handler, which has the service keytab. A request only gets through if
//     its "Authorization: Negotiate ..." header holds an AP-REQ that
//     decrypts and verifies with that key.
//   - krb5.conf points at a counting KDC listener, so any attempt to reach
//     a KDC would be counted, and the test requires a count of zero.
//
// The SPN set in the Server config differs from the one the transport would
// derive from the host (HTTP/127.0.0.1), and the ccache holds only the
// configured SPN. So the request only succeeds if KerberosSPN and
// KerberosCCache reach the Kerberos config.
func TestNewKeyfactorClient_Kerberos_CCacheSendsNegotiate(t *testing.T) {
	isolateKerberosEnv(t)

	const spn = "HTTP/command.test.gokrb5"
	now := time.Now()
	start, end := now.Add(-time.Minute), now.Add(time.Hour)
	clientName := types.NewPrincipalName(nametype.KRB_NT_PRINCIPAL, "alice")

	serviceKT := keytab.New()
	if err := serviceKT.AddEntry(spn, testKrbRealm, "test-only-service-key", now, 1, etypeID.AES256_CTS_HMAC_SHA1_96); err != nil {
		t.Fatalf("failed to add service keytab entry: %v", err)
	}
	kdcKT := keytab.New()
	krbtgt := "krbtgt/" + testKrbRealm
	if err := kdcKT.AddEntry(krbtgt, testKrbRealm, "test-only-krbtgt-key", now, 1, etypeID.AES256_CTS_HMAC_SHA1_96); err != nil {
		t.Fatalf("failed to add krbtgt keytab entry: %v", err)
	}

	tgt, tgtKey := newTestTicket(t, kdcKT, clientName, types.NewPrincipalName(nametype.KRB_NT_SRV_INST, krbtgt), start, end)
	svcTkt, svcKey := newTestTicket(t, serviceKT, clientName, types.NewPrincipalName(nametype.KRB_NT_SRV_INST, spn), start, end)
	ccachePath := writeTestCCache(t, clientName, testKrbRealm, []testCCacheEntry{
		{ticket: tgt, sessionKey: tgtKey, start: start, end: end},
		{ticket: svcTkt, sessionKey: svcKey, start: start, end: end},
	})

	kdcAddr, kdcConns := countingKDC(t)
	krb5Conf := writeKrb5Conf(t, testKrbRealm, kdcAddr)

	var (
		mu             sync.Mutex
		authHeaders    []string
		authedRequests []string
	)
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authedRequests = append(authedRequests, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-keyfactor-product-version", "99.9.9")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`["endpoint1"]`))
	})
	spnegoHandler := spnego.SPNEGOKRB5Authenticate(inner, serviceKT)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		mu.Unlock()
		spnegoHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("failed to parse test server URL: %v", err)
	}
	caPath := filepath.Join(t.TempDir(), "command-ca.pem")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatalf("failed to write CA cert: %v", err)
	}
	missingKeytab := filepath.Join(t.TempDir(), "unused.keytab")

	cfg := &auth_providers.Server{
		Host:          u.Host,
		Port:          8443,
		APIPath:       "KeyfactorAPI",
		CACertPath:    caPath,
		SkipTLSVerify: true,
		ClientTimeout: 45,
		// The ccache is used first; the remaining credentials are set only
		// to check that they're mapped.
		Username:       "alice",
		Password:       "test-only-password",
		KerberosRealm:  strings.ToLower(testKrbRealm),
		KerberosKeytab: missingKeytab,
		KerberosConfig: krb5Conf,
		KerberosCCache: ccachePath,
		KerberosSPN:    spn,
	}

	ctx := context.Background()
	client, err := NewKeyfactorClient(cfg, &ctx)
	if err != nil {
		t.Fatalf("NewKeyfactorClient failed for a Kerberos ccache config: %v", err)
	}

	kerberosCfg, ok := client.AuthClient.(*auth_providers.CommandAuthConfigKerberos)
	if !ok {
		t.Fatalf("expected AuthClient to be *auth_providers.CommandAuthConfigKerberos, got %T", client.AuthClient)
	}
	checks := []struct {
		field string
		got   interface{}
		want  interface{}
	}{
		{"CommandHostName", kerberosCfg.CommandHostName, u.Host},
		{"CommandPort", kerberosCfg.CommandPort, 8443},
		{"CommandAPIPath", kerberosCfg.CommandAPIPath, "KeyfactorAPI"},
		{"CommandCACert", kerberosCfg.CommandCACert, caPath},
		{"SkipVerify", kerberosCfg.SkipVerify, true},
		{"HttpClientTimeout", kerberosCfg.HttpClientTimeout, 45},
		{"Username", kerberosCfg.Username, "alice"},
		{"Password", kerberosCfg.Password, "test-only-password"},
		{"Realm", kerberosCfg.Realm, testKrbRealm},
		{"KeytabPath", kerberosCfg.KeytabPath, missingKeytab},
		{"ConfigPath", kerberosCfg.ConfigPath, krb5Conf},
		{"CCachePath", kerberosCfg.CCachePath, ccachePath},
		{"SPN", kerberosCfg.SPN, spn},
		{"DisablePAFXFast", kerberosCfg.DisablePAFXFast, false},
		{"GetCommandVersion()", client.AuthClient.GetCommandVersion(), "99.9.9"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %#v, want %#v", c.field, c.got, c.want)
		}
	}

	// The cached client is what sendRequest uses. It must carry SPNEGO auth
	// and must not have an overall Timeout, matching basic and oauth.
	httpClient, err := client.getHttpClient()
	if err != nil {
		t.Fatalf("getHttpClient failed: %v", err)
	}
	if httpClient != client.httpClient {
		t.Errorf("getHttpClient() did not return the client cached by NewKeyfactorClient")
	}
	if httpClient.Timeout != 0 {
		t.Errorf("cached http.Client.Timeout = %s, want 0 (same as the basic and oauth branches)", httpClient.Timeout)
	}

	// A follow-up request through the cached client gets a fresh AP-REQ for
	// the same service ticket.
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/KeyfactorAPI/Certificates", nil)
	if err != nil {
		t.Fatalf("failed to build request: %v", err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("request through the cached Kerberos client failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("request through the cached Kerberos client got status %d, want 200 (SPNEGO rejected)", resp.StatusCode)
	}

	mu.Lock()
	defer mu.Unlock()
	wantPaths := []string{"/KeyfactorAPI/Status/Endpoints", "/KeyfactorAPI/Certificates"}
	if len(authedRequests) != len(wantPaths) {
		t.Fatalf("SPNEGO-authenticated requests = %v, want %v", authedRequests, wantPaths)
	}
	for i, p := range wantPaths {
		if authedRequests[i] != p {
			t.Errorf("SPNEGO-authenticated request %d = %q, want %q", i, authedRequests[i], p)
		}
	}
	if len(authHeaders) != len(wantPaths) {
		t.Fatalf("server saw %d requests, want %d", len(authHeaders), len(wantPaths))
	}
	for i, h := range authHeaders {
		if !strings.HasPrefix(h, "Negotiate ") || len(h) <= len("Negotiate ") {
			t.Errorf("request %d Authorization header = %q, want \"Negotiate <token>\"", i, h)
		}
	}
	if n := kdcConns.Load(); n != 0 {
		t.Errorf("expected no KDC connections for a ccache with a valid service ticket, got %d", n)
	}
}

// TestNewKeyfactorClient_NoCredentials_StillUnsupported checks that a config
// with no basic, oauth or Kerberos credentials still gets the
// "unsupported auth type" error.
func TestNewKeyfactorClient_NoCredentials_StillUnsupported(t *testing.T) {
	cfg := &auth_providers.Server{Host: "command.example.test"}
	ctx := context.Background()
	client, err := NewKeyfactorClient(cfg, &ctx)
	if err == nil {
		t.Fatalf("expected an error for a config with no credentials, got client %+v", client)
	}
	if !strings.Contains(err.Error(), "unsupported auth type or authentication cfg: ''") {
		t.Errorf("unexpected error: %v", err)
	}
}
