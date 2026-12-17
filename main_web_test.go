// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// runMainEnv makes the test binary run main() instead of the tests, so that
// the tests can start the exporter as a separate process.
const runMainEnv = "STATSD_EXPORTER_TEST_RUN_MAIN"

// basicAuthHash is the bcrypt hash of the password "statsd".
const basicAuthHash = "$2a$04$a0kFZnfbDkiKqAD95JdBluotEhMKzkfjMEuHRhC1avPfr5Nk0yWwi"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestWebConfig(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test that starts the exporter in short mode")
	}

	dir := t.TempDir()
	certFile, keyFile, caPool := writeSelfSignedCert(t, dir)

	type request struct {
		scheme     string
		user       string
		password   string
		wantStatus int
	}
	for _, tc := range []struct {
		name      string
		webConfig string
		requests  []request
	}{
		{
			name: "no web config",
			requests: []request{
				{scheme: "http", wantStatus: http.StatusOK},
			},
		},
		{
			name: "tls",
			webConfig: fmt.Sprintf(
				"tls_server_config:\n  cert_file: %s\n  key_file: %s\n",
				certFile, keyFile,
			),
			requests: []request{
				{scheme: "https", wantStatus: http.StatusOK},
				{scheme: "http", wantStatus: http.StatusBadRequest},
			},
		},
		{
			name:      "basic auth",
			webConfig: fmt.Sprintf("basic_auth_users:\n  statsd: %s\n", basicAuthHash),
			requests: []request{
				{scheme: "http", wantStatus: http.StatusUnauthorized},
				{scheme: "http", user: "statsd", password: "wrong", wantStatus: http.StatusUnauthorized},
				{scheme: "http", user: "statsd", password: "statsd", wantStatus: http.StatusOK},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := freeAddress(t)
			args := []string{
				"--web.listen-address=" + addr,
				"--statsd.listen-udp=127.0.0.1:0",
				"--statsd.listen-tcp=",
			}
			if tc.webConfig != "" {
				webConfigFile := filepath.Join(t.TempDir(), "web-config.yml")
				if err := os.WriteFile(webConfigFile, []byte(tc.webConfig), 0o600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--web.config.file="+webConfigFile)
			}
			startExporter(t, addr, args)

			client := &http.Client{
				Timeout: 5 * time.Second,
				Transport: &http.Transport{
					TLSClientConfig: &tls.Config{RootCAs: caPool},
				},
			}
			for _, r := range tc.requests {
				req, err := http.NewRequest(http.MethodGet, r.scheme+"://"+addr+"/metrics", nil)
				if err != nil {
					t.Fatal(err)
				}
				if r.user != "" {
					req.SetBasicAuth(r.user, r.password)
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("%s request as %q: %v", r.scheme, r.user, err)
				}
				resp.Body.Close()
				if resp.StatusCode != r.wantStatus {
					t.Errorf("%s request as %q: got status %d, want %d", r.scheme, r.user, resp.StatusCode, r.wantStatus)
				}
			}
		})
	}
}

// startExporter runs the exporter with args and waits until it accepts
// connections on addr. The exporter is stopped when the test ends.
func startExporter(t *testing.T, addr string, args []string) {
	t.Helper()

	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), runMainEnv+"=1")
	if testing.Verbose() {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			cmd.Process.Kill()
		}
		<-exited
	})

	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			conn.Close()
			return
		}
		select {
		case err := <-exited:
			exited <- err
			t.Fatalf("exporter exited before listening on %s: %v", addr, err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("exporter did not listen on %s: %v", addr, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// freeAddress returns a local TCP address that is free at the time of the
// call.
func freeAddress(t *testing.T) string {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// writeSelfSignedCert writes a self-signed certificate for 127.0.0.1 and its
// key to dir, and returns their paths and a pool that trusts the certificate.
func writeSelfSignedCert(t *testing.T, dir string) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "statsd_exporter test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	certFile = filepath.Join(dir, "server.crt")
	keyFile = filepath.Join(dir, "server.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return certFile, keyFile, pool
}
