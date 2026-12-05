package proxy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/travisennis/cake-proxy/internal/capture"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T, name string) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "cake-proxy test CA " + name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testCA{
		cert: cert,
		key:  key,
		pem:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

func (ca testCA) issue(t *testing.T, dnsNames []string, ips []net.IP) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "cake-proxy test upstream"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func writePEMFile(t *testing.T, pemBytes []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "upstream-ca.pem")
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeTestCA(t *testing.T, ca testCA) string {
	t.Helper()
	return writePEMFile(t, ca.pem)
}

func selfSignedServerCert(t *testing.T, dnsNames []string, ips []net.IP) (tls.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(3),
		Subject:               pkix.Name{CommonName: "cake-proxy self-signed upstream"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func startTLSUpstream(t *testing.T, cert tls.Certificate) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"model":"m","choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func newTLSRelay(t *testing.T, upstreamURL, caFile string) (*capture.Store, *httptest.Server) {
	t.Helper()
	store, err := capture.New("", 10, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(upstreamURL + "/api/v1")
	if err != nil {
		t.Fatal(err)
	}
	relay, err := New(Options{
		Upstream:       target,
		UpstreamCAFile: caFile,
		Store:          store,
		MaxBodyBytes:   1 << 20,
		Logger:         slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(relay)
	t.Cleanup(server.Close)
	return store, server
}

func TestUpstreamCAFileTrust(t *testing.T) {
	trusted := newTestCA(t, "trusted")
	unrelated := newTestCA(t, "unrelated")
	trustedFile := writeTestCA(t, trusted)
	unrelatedFile := writeTestCA(t, unrelated)

	matching := startTLSUpstream(t, trusted.issue(t, nil, []net.IP{net.ParseIP("127.0.0.1")}))
	otherName := startTLSUpstream(t, trusted.issue(t, []string{"another.example"}, nil))
	selfSignedCert, selfSignedPEM := selfSignedServerCert(t, nil, []net.IP{net.ParseIP("127.0.0.1")})
	selfSigned := startTLSUpstream(t, selfSignedCert)
	selfSignedFile := writePEMFile(t, selfSignedPEM)

	tests := []struct {
		name      string
		upstream  *httptest.Server
		caFile    string
		wantOK    bool
		wantError bool
	}{
		{
			name:      "default trust rejects self-signed cert",
			upstream:  matching,
			wantError: true,
		},
		{
			name:     "matching CA is trusted",
			upstream: matching,
			caFile:   trustedFile,
			wantOK:   true,
		},
		{
			name:      "unrelated CA is rejected",
			upstream:  matching,
			caFile:    unrelatedFile,
			wantError: true,
		},
		{
			name:      "hostname mismatch is rejected",
			upstream:  otherName,
			caFile:    trustedFile,
			wantError: true,
		},
		{
			name:      "default trust rejects self-signed leaf",
			upstream:  selfSigned,
			wantError: true,
		},
		{
			name:     "self-signed leaf is trusted when supplied",
			upstream: selfSigned,
			caFile:   selfSignedFile,
			wantOK:   true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, server := newTLSRelay(t, tc.upstream.URL, tc.caFile)
			response, err := (&http.Client{Timeout: 5 * time.Second}).Post(
				server.URL+"/v1/chat/completions",
				"application/json",
				strings.NewReader(`{"model":"m"}`),
			)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, _ := io.ReadAll(response.Body)
			record := waitForRecord(t, store, response.Header.Get("X-Cake-Proxy-Exchange"))

			if tc.wantOK {
				if response.StatusCode != http.StatusOK {
					t.Fatalf("status = %d, body = %s", response.StatusCode, body)
				}
				if !strings.Contains(string(body), `"ok"`) {
					t.Fatalf("body = %s", body)
				}
				if record.State != capture.StateComplete {
					t.Fatalf("state = %q, error = %q", record.State, record.Error)
				}
				return
			}
			if response.StatusCode != http.StatusBadGateway {
				t.Fatalf("status = %d, body = %s", response.StatusCode, body)
			}
			if record.State != capture.StateError {
				t.Fatalf("state = %q", record.State)
			}
			if !strings.Contains(strings.ToLower(record.Error), "certificate") {
				t.Fatalf("error does not mention certificate verification: %q", record.Error)
			}
		})
	}
}

func TestUpstreamCAFileValidation(t *testing.T) {
	dir := t.TempDir()
	valid := writeTestCA(t, newTestCA(t, "valid"))
	invalid := filepath.Join(dir, "invalid.pem")
	if err := os.WriteFile(invalid, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	httpsUpstream := &url.URL{Scheme: "https", Host: "upstream.test"}
	tests := []struct {
		name     string
		upstream *url.URL
		caFile   string
		want     string
	}{
		{
			name:     "missing file",
			upstream: httpsUpstream,
			caFile:   filepath.Join(dir, "missing.pem"),
			want:     "read -upstream-ca-file",
		},
		{
			name:     "invalid PEM",
			upstream: httpsUpstream,
			caFile:   invalid,
			want:     "contains no PEM-encoded certificates",
		},
		{
			name:     "empty file",
			upstream: httpsUpstream,
			caFile:   empty,
			want:     "contains no PEM-encoded certificates",
		},
		{
			name:     "HTTP upstream",
			upstream: &url.URL{Scheme: "http", Host: "upstream.test"},
			caFile:   valid,
			want:     "requires an https upstream",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			relay, err := New(Options{Upstream: tc.upstream, UpstreamCAFile: tc.caFile})
			if err == nil {
				t.Fatalf("New succeeded: %#v", relay)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want %q", err, tc.want)
			}
		})
	}

	relay, err := New(Options{Upstream: httpsUpstream, UpstreamCAFile: valid})
	if err != nil {
		t.Fatalf("valid CA file: %v", err)
	}
	transport, ok := relay.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T", relay.client.Transport)
	}
	if transport.TLSClientConfig == nil || transport.TLSClientConfig.RootCAs == nil {
		t.Fatalf("TLS config does not carry custom roots: %#v", transport.TLSClientConfig)
	}
	if transport.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("custom roots disabled certificate verification")
	}
}
