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
	"io"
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
	"github.com/jcmturner/gokrb5/v8/crypto"
	"github.com/jcmturner/gokrb5/v8/iana/etypeID"
	"github.com/jcmturner/gokrb5/v8/iana/keyusage"
	"github.com/jcmturner/gokrb5/v8/iana/msgtype"
	"github.com/jcmturner/gokrb5/v8/iana/nametype"
	"github.com/jcmturner/gokrb5/v8/iana/patype"
	"github.com/jcmturner/gokrb5/v8/keytab"
	"github.com/jcmturner/gokrb5/v8/messages"
	"github.com/jcmturner/gokrb5/v8/spnego"
	"github.com/jcmturner/gokrb5/v8/types"
)

// Every test in this file runs offline. Where a KDC address is needed it is a
// closed, counting or serving localhost port, and the Command server is an
// httptest server. Every Kerberos ticket (in the ccache test, and from the
// serving fake KDC) is made by the test with gokrb5 and throwaway in-memory
// keys, for a made-up realm.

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

// servingKDC is a localhost KDC for testKrbRealm that issues real tickets. It
// speaks the RFC 4120 TCP framing (a 4-byte big-endian length, then the
// message) and records every AS-REQ and TGS-REQ it reads. It follows the
// serving fake KDC in keyfactor-auth-client-go's auth_kerberos_fakekdc_test.go.
//
// It doesn't ask for pre-authentication, so a password or keytab login is
// exactly one AS-REQ. The AS-REP is encrypted with the key derived from
// clientPassword (default salt), so only a client with that password, or a
// keytab entry made from it, can decrypt it.
type servingKDC struct {
	addr           string
	clientPassword string
	krbtgtKT       *keytab.Keytab
	// serviceKT holds the keys of the service principals tickets are issued
	// for. The fake Command server verifies SPNEGO tokens with it.
	serviceKT *keytab.Keytab

	mu        sync.Mutex
	asReqs    []messages.ASReq
	tgsReqs   int
	replyErrs []error
}

// startServingKDC starts a servingKDC and stops it when the test ends. A
// reply the KDC failed to build fails the test then.
func startServingKDC(t *testing.T, clientPassword string, serviceKT *keytab.Keytab) *servingKDC {
	t.Helper()
	krbtgtKT := keytab.New()
	if err := krbtgtKT.AddEntry(
		"krbtgt/"+testKrbRealm, testKrbRealm, "test-only-krbtgt-key", time.Now(), 1, etypeID.AES256_CTS_HMAC_SHA1_96,
	); err != nil {
		t.Fatalf("failed to add krbtgt keytab entry: %v", err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen for fake KDC: %v", err)
	}
	k := &servingKDC{
		addr:           l.Addr().String(),
		clientPassword: clientPassword,
		krbtgtKT:       krbtgtKT,
		serviceKT:      serviceKT,
	}
	var handlers sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, aErr := l.Accept()
			if aErr != nil {
				return
			}
			handlers.Add(1)
			go func() {
				defer handlers.Done()
				k.handle(conn)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		<-done
		handlers.Wait()
		k.mu.Lock()
		defer k.mu.Unlock()
		for _, rErr := range k.replyErrs {
			t.Errorf("fake KDC failed to build a reply: %v", rErr)
		}
	})
	return k
}

// handle reads one KDC request from conn, records it and writes the reply.
func (k *servingKDC) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	var size [4]byte
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		return
	}
	n := binary.BigEndian.Uint32(size[:])
	if n == 0 || n > 1<<20 {
		return
	}
	msg := make([]byte, n)
	if _, err := io.ReadFull(conn, msg); err != nil {
		return
	}

	var (
		rep    []byte
		rErr   error
		asReq  messages.ASReq
		tgsReq messages.TGSReq
	)
	switch {
	case asReq.Unmarshal(msg) == nil:
		k.mu.Lock()
		k.asReqs = append(k.asReqs, asReq)
		k.mu.Unlock()
		rep, rErr = k.asRep(asReq)
	case tgsReq.Unmarshal(msg) == nil:
		k.mu.Lock()
		k.tgsReqs++
		k.mu.Unlock()
		rep, rErr = k.tgsRep(tgsReq)
	default:
		return
	}
	if rErr != nil {
		k.mu.Lock()
		k.replyErrs = append(k.replyErrs, rErr)
		k.mu.Unlock()
		return
	}
	out := make([]byte, 4, 4+len(rep))
	binary.BigEndian.PutUint32(out, uint32(len(rep)))
	_, _ = conn.Write(append(out, rep...))
}

// asRep issues a TGT for the AS-REQ's client.
func (k *servingKDC) asRep(req messages.ASReq) ([]byte, error) {
	now := time.Now().UTC().Truncate(time.Second)
	end := now.Add(time.Hour)
	tgt, sessionKey, err := messages.NewTicket(
		req.ReqBody.CName, req.ReqBody.Realm,
		req.ReqBody.SName, req.ReqBody.Realm,
		types.NewKrbFlags(), k.krbtgtKT, etypeID.AES256_CTS_HMAC_SHA1_96, 1,
		now, now, end, end,
	)
	if err != nil {
		return nil, fmt.Errorf("AS-REP: failed to issue TGT: %w", err)
	}
	clientKey, _, err := crypto.GetKeyFromPassword(
		k.clientPassword, req.ReqBody.CName, req.ReqBody.Realm, etypeID.AES256_CTS_HMAC_SHA1_96, types.PADataSequence{},
	)
	if err != nil {
		return nil, fmt.Errorf("AS-REP: failed to derive client key: %w", err)
	}
	encPart, err := kdcRepEncPart(sessionKey, clientKey, keyusage.AS_REP_ENCPART, 1, req.ReqBody, now, end)
	if err != nil {
		return nil, fmt.Errorf("AS-REP: %w", err)
	}
	rep := messages.ASRep{KDCRepFields: messages.KDCRepFields{
		PVNO:    5,
		MsgType: msgtype.KRB_AS_REP,
		CRealm:  req.ReqBody.Realm,
		CName:   req.ReqBody.CName,
		Ticket:  tgt,
		EncPart: encPart,
	}}
	return rep.Marshal()
}

// tgsRep issues a service ticket for the TGS-REQ's service principal. It
// decrypts the TGT in the request's PA-TGS-REQ to get the session key the
// reply is encrypted with.
func (k *servingKDC) tgsRep(req messages.TGSReq) ([]byte, error) {
	var apReq messages.APReq
	found := false
	for _, pa := range req.PAData {
		if pa.PADataType == patype.PA_TGS_REQ {
			if err := apReq.Unmarshal(pa.PADataValue); err != nil {
				return nil, fmt.Errorf("TGS-REP: failed to unmarshal PA-TGS-REQ: %w", err)
			}
			found = true
		}
	}
	if !found {
		return nil, fmt.Errorf("TGS-REP: TGS-REQ has no PA-TGS-REQ")
	}
	if err := apReq.Ticket.DecryptEncPart(k.krbtgtKT, nil); err != nil {
		return nil, fmt.Errorf("TGS-REP: failed to decrypt TGT: %w", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	end := now.Add(time.Hour)
	svcTkt, svcKey, err := messages.NewTicket(
		req.ReqBody.CName, req.ReqBody.Realm,
		req.ReqBody.SName, req.ReqBody.Realm,
		types.NewKrbFlags(), k.serviceKT, etypeID.AES256_CTS_HMAC_SHA1_96, 1,
		now, now, end, end,
	)
	if err != nil {
		return nil, fmt.Errorf("TGS-REP: failed to issue service ticket for %s: %w", req.ReqBody.SName.PrincipalNameString(), err)
	}
	encPart, err := kdcRepEncPart(
		svcKey, apReq.Ticket.DecryptedEncPart.Key, keyusage.TGS_REP_ENCPART_SESSION_KEY, 0, req.ReqBody, now, end,
	)
	if err != nil {
		return nil, fmt.Errorf("TGS-REP: %w", err)
	}
	rep := messages.TGSRep{KDCRepFields: messages.KDCRepFields{
		PVNO:    5,
		MsgType: msgtype.KRB_TGS_REP,
		CRealm:  req.ReqBody.Realm,
		CName:   req.ReqBody.CName,
		Ticket:  svcTkt,
		EncPart: encPart,
	}}
	return rep.Marshal()
}

// kdcRepEncPart builds and encrypts the enc-part of an AS-REP or TGS-REP that
// hands the client ticketKey for the ticket requested in body. It sets no
// flags, so gokrb5 doesn't look for an encrypted FAST reply in the AS-REP.
func kdcRepEncPart(
	ticketKey, replyKey types.EncryptionKey,
	usage uint32, kvno int,
	body messages.KDCReqBody,
	start, end time.Time,
) (types.EncryptedData, error) {
	part := messages.EncKDCRepPart{
		Key:       ticketKey,
		LastReqs:  []messages.LastReq{{LRType: 0, LRValue: start}},
		Nonce:     body.Nonce,
		Flags:     types.NewKrbFlags(),
		AuthTime:  start,
		StartTime: start,
		EndTime:   end,
		RenewTill: end,
		SRealm:    body.Realm,
		SName:     body.SName,
	}
	b, err := part.Marshal()
	if err != nil {
		return types.EncryptedData{}, fmt.Errorf("failed to marshal enc-part: %w", err)
	}
	ed, err := crypto.GetEncryptedData(b, replyKey, usage, kvno)
	if err != nil {
		return types.EncryptedData{}, fmt.Errorf("failed to encrypt enc-part: %w", err)
	}
	return ed, nil
}

// asReqCount and tgsReqCount return how many AS-REQs and TGS-REQs the KDC
// has read so far; recordedASReqs returns a copy of the AS-REQs.
func (k *servingKDC) asReqCount() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.asReqs)
}

func (k *servingKDC) tgsReqCount() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.tgsReqs
}

func (k *servingKDC) recordedASReqs() []messages.ASReq {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]messages.ASReq(nil), k.asReqs...)
}

// writeTestKeytab writes a keytab with one AES256 entry for user in
// testKrbRealm, derived from password, and returns its path.
func writeTestKeytab(t *testing.T, user, password string) string {
	t.Helper()
	kt := keytab.New()
	if err := kt.AddEntry(user, testKrbRealm, password, time.Now(), 1, etypeID.AES256_CTS_HMAC_SHA1_96); err != nil {
		t.Fatalf("failed to add keytab entry: %v", err)
	}
	b, err := kt.Marshal()
	if err != nil {
		t.Fatalf("failed to marshal keytab: %v", err)
	}
	p := filepath.Join(t.TempDir(), user+".keytab")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatalf("failed to write keytab: %v", err)
	}
	return p
}

// spnegoCommandServer is a fake Command server behind gokrb5's server-side
// SPNEGO handler. A request only gets through, and is counted, if its
// "Authorization: Negotiate ..." token verifies with a key in serviceKT.
func spnegoCommandServer(t *testing.T, serviceKT *keytab.Keytab) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var authed atomic.Int32
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authed.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`["endpoint1"]`))
	})
	srv := httptest.NewTLSServer(spnego.SPNEGOKRB5Authenticate(inner, serviceKT))
	t.Cleanup(srv.Close)
	return srv, &authed
}

// getStatusCode sends a GET through c and returns the response status code.
func getStatusCode(c *http.Client, url string) (int, error) {
	resp, err := c.Get(url)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// TestNewKerberosAuthConfig_MapsEveryServerField checks the Server ->
// CommandAuthConfigKerberos mapping field by field, and that GetServerConfig()
// gives the same Server back, with KerberosDisablePAFXFast both false and
// true. No network and no environment are involved: the builder methods and
// GetServerConfig() don't read either.
func TestNewKerberosAuthConfig_MapsEveryServerField(t *testing.T) {
	for _, disablePAFXFast := range []bool{false, true} {
		t.Run(fmt.Sprintf("KerberosDisablePAFXFast=%t", disablePAFXFast), func(t *testing.T) {
			cfg := &auth_providers.Server{
				Host:                    "command.example.test",
				Port:                    8443,
				APIPath:                 "CustomAPI",
				CACertPath:              "/etc/ssl/command-ca.pem",
				SkipTLSVerify:           true,
				ClientTimeout:           123,
				Username:                "svc-terraform",
				Password:                "test-only-password",
				Domain:                  "EXAMPLE",
				KerberosRealm:           "example.test",
				KerberosKeytab:          "/etc/keytabs/svc-terraform.keytab",
				KerberosConfig:          "/etc/custom-krb5.conf",
				KerberosCCache:          "/tmp/krb5cc_svc",
				KerberosSPN:             "HTTP/command.example.test",
				KerberosDisablePAFXFast: disablePAFXFast,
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
				{"DisablePAFXFast", k.DisablePAFXFast, disablePAFXFast},
			}
			for _, c := range checks {
				if c.got != c.want {
					t.Errorf("%s = %#v, want %#v", c.field, c.got, c.want)
				}
			}

			// Round trip: what the Kerberos config reports back must describe
			// the same server and credentials, and must still dispatch as
			// Kerberos.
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
				{"KerberosDisablePAFXFast", rt.KerberosDisablePAFXFast, disablePAFXFast},
				{"AuthType", rt.AuthType, "kerberos"},
				{"GetAuthType()", rt.GetAuthType(), "kerberos"},
			}
			for _, c := range rtChecks {
				if c.got != c.want {
					t.Errorf("GetServerConfig().%s = %#v, want %#v", c.field, c.got, c.want)
				}
			}
		})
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

// TestNewKeyfactorClient_Kerberos_OneASExchange checks that NewKeyfactorClient
// logs in to the KDC once (one AS exchange) for password and keytab
// credentials, and that later requests reuse that login: requests through the
// client sendRequest uses, and through new clients from
// AuthClient.GetHttpClient(). The fake KDC issues real tickets, and the fake
// Command server only lets a request through if its SPNEGO token verifies
// with the service key.
//
// It also checks on the wire that Server.KerberosDisablePAFXFast reaches the
// gokrb5 client that logs in: gokrb5 adds a PA-REQ-ENC-PA-REP entry to every
// AS-REQ unless PA-FX-FAST is disabled.
func TestNewKeyfactorClient_Kerberos_OneASExchange(t *testing.T) {
	const (
		spn      = "HTTP/command.test.gokrb5"
		password = "test-only-password"
		// followUps is how many requests each of the two follow-up loops sends.
		followUps = 3
	)
	modes := []struct {
		name      string
		configure func(t *testing.T, cfg *auth_providers.Server)
	}{
		{
			name: "password",
			configure: func(t *testing.T, cfg *auth_providers.Server) {
				cfg.Password = password
			},
		},
		{
			name: "keytab",
			configure: func(t *testing.T, cfg *auth_providers.Server) {
				cfg.KerberosKeytab = writeTestKeytab(t, "alice", password)
			},
		},
	}

	for _, mode := range modes {
		for _, disablePAFXFast := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/KerberosDisablePAFXFast=%t", mode.name, disablePAFXFast), func(t *testing.T) {
				isolateKerberosEnv(t)
				serviceKT := keytab.New()
				if err := serviceKT.AddEntry(
					spn, testKrbRealm, "test-only-service-key", time.Now(), 1, etypeID.AES256_CTS_HMAC_SHA1_96,
				); err != nil {
					t.Fatalf("failed to add service keytab entry: %v", err)
				}
				kdc := startServingKDC(t, password, serviceKT)
				srv, authed := spnegoCommandServer(t, serviceKT)
				u, err := url.Parse(srv.URL)
				if err != nil {
					t.Fatalf("failed to parse test server URL: %v", err)
				}

				cfg := &auth_providers.Server{
					Host:           u.Host,
					APIPath:        "KeyfactorAPI",
					SkipTLSVerify:  true,
					Username:       "alice",
					KerberosRealm:  strings.ToLower(testKrbRealm),
					KerberosConfig: writeKrb5Conf(t, testKrbRealm, kdc.addr),
					// The service keytab only has this SPN. Derived from the
					// host, the SPN would be HTTP/127.0.0.1.
					KerberosSPN:             spn,
					KerberosDisablePAFXFast: disablePAFXFast,
				}
				mode.configure(t, cfg)

				ctx := context.Background()
				client, err := NewKeyfactorClient(cfg, &ctx)
				if err != nil {
					t.Fatalf("NewKeyfactorClient failed: %v", err)
				}
				if n := kdc.asReqCount(); n != 1 {
					t.Errorf("NewKeyfactorClient made %d AS exchanges, want 1", n)
				}
				if n := authed.Load(); n != 1 {
					t.Errorf("Command saw %d SPNEGO-authenticated requests from NewKeyfactorClient, want 1 (Status/Endpoints)", n)
				}

				// The client sendRequest uses wraps the transport that
				// Authenticate() built and checked, and has no Timeout.
				kerberosCfg, ok := client.AuthClient.(*auth_providers.CommandAuthConfigKerberos)
				if !ok {
					t.Fatalf("expected AuthClient to be *auth_providers.CommandAuthConfigKerberos, got %T", client.AuthClient)
				}
				httpClient, err := client.getHttpClient()
				if err != nil {
					t.Fatalf("getHttpClient failed: %v", err)
				}
				if kerberosCfg.HttpClient == nil || httpClient.Transport != kerberosCfg.HttpClient.Transport {
					t.Errorf("cached http.Client does not use the transport Authenticate() built")
				}
				if httpClient.Timeout != 0 {
					t.Errorf("cached http.Client.Timeout = %s, want 0 (same as the basic and oauth branches)", httpClient.Timeout)
				}

				certsURL := srv.URL + "/KeyfactorAPI/Certificates"
				for i := 0; i < followUps; i++ {
					code, gErr := getStatusCode(httpClient, certsURL)
					if gErr != nil || code != http.StatusOK {
						t.Fatalf("request %d through the cached client: status %d, err %v; want 200", i, code, gErr)
					}
				}
				for i := 0; i < followUps; i++ {
					c, cErr := client.AuthClient.GetHttpClient()
					if cErr != nil {
						t.Fatalf("AuthClient.GetHttpClient() call %d failed: %v", i, cErr)
					}
					if c.Transport != httpClient.Transport {
						t.Errorf("AuthClient.GetHttpClient() call %d returned a client with another transport", i)
					}
					code, gErr := getStatusCode(c, certsURL)
					if gErr != nil || code != http.StatusOK {
						t.Fatalf("request through AuthClient.GetHttpClient() client %d: status %d, err %v; want 200", i, code, gErr)
					}
				}

				if n := kdc.asReqCount(); n != 1 {
					t.Errorf("AS exchanges after %d more requests = %d, want 1", 2*followUps, n)
				}
				// gokrb5 caches the service ticket, so the only TGS exchange is
				// the one for NewKeyfactorClient's Status/Endpoints request.
				if n := kdc.tgsReqCount(); n != 1 {
					t.Errorf("TGS exchanges = %d, want 1", n)
				}
				if n := authed.Load(); n != int32(1+2*followUps) {
					t.Errorf("Command saw %d SPNEGO-authenticated requests, want %d", n, 1+2*followUps)
				}
				for i, req := range kdc.recordedASReqs() {
					if got := req.PAData.Contains(patype.PA_REQ_ENC_PA_REP); got != !disablePAFXFast {
						t.Errorf(
							"AS-REQ %d carries PA-REQ-ENC-PA-REP = %t, want %t (KerberosDisablePAFXFast=%t)",
							i, got, !disablePAFXFast, disablePAFXFast,
						)
					}
				}
			})
		}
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
