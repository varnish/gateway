package tls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/varnish/gateway/internal/varnishtest"
)

// writeCert writes a self-signed certificate and its key to dir/name.pem.
func writeCert(t *testing.T, dir, name, host, commonName string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: commonName},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("x509.MarshalPKCS8PrivateKey: %v", err)
	}
	out := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	path := filepath.Join(dir, name+".pem")
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatalf("os.WriteFile(%s): %v", path, err)
	}
}

// TestTLSReloadAgainstVarnishd renews, adds and removes certificates while
// varnishd runs. The mock cannot show that varnishd's certificate list is
// parsed correctly, or that it accepts the discard and load sequence.
func TestTLSReloadAgainstVarnishd(t *testing.T) {
	v := varnishtest.Start(t,
		"-a", "https-1=127.0.0.1:0,https",
		"-a", "https-2=127.0.0.1:0,https")
	if err := v.LoadVCL("boot", "vcl 4.1;\nbackend default none;\n"); err != nil {
		t.Fatalf("load VCL: %v", err)
	}
	if err := v.Use("boot"); err != nil {
		t.Fatalf("vcl.use: %v", err)
	}
	if err := v.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	servedCN := func(listener, host string) string {
		t.Helper()
		conn, err := tls.Dial("tcp", v.NamedListenAddr(listener), &tls.Config{
			ServerName:         host,
			InsecureSkipVerify: true, // self-signed; only the subject matters
		})
		if err != nil {
			t.Fatalf("tls.Dial(%s, %s): %v", listener, host, err)
		}
		defer conn.Close()
		return conn.ConnectionState().PeerCertificates[0].Subject.CommonName
	}
	expect := func(host, want string) {
		t.Helper()
		for _, listener := range []string{"https-1", "https-2"} {
			if got := servedCN(listener, host); got != want {
				t.Errorf("%s on %s: served certificate %q, want %q", host, listener, got, want)
			}
		}
	}

	dir := t.TempDir()
	r := New(v.CLI(), dir, slog.New(slog.DiscardHandler))

	writeCert(t, dir, "ns-a", "a.example.com", "a one")
	if err := r.LoadAll(); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	expect("a.example.com", "a one")

	// Two renewals: the second has to cope with what the first left behind.
	for _, cn := range []string{"a two", "a three"} {
		writeCert(t, dir, "ns-a", "a.example.com", cn)
		if err := r.reloadAllCerts(); err != nil {
			t.Fatalf("reloadAllCerts (%s): %v", cn, err)
		}
		expect("a.example.com", cn)
	}

	writeCert(t, dir, "ns-b", "b.example.com", "b one")
	if err := r.reloadAllCerts(); err != nil {
		t.Fatalf("reloadAllCerts (add): %v", err)
	}
	expect("a.example.com", "a three")
	expect("b.example.com", "b one")

	if err := os.Remove(filepath.Join(dir, "ns-a.pem")); err != nil {
		t.Fatalf("os.Remove: %v", err)
	}
	if err := r.reloadAllCerts(); err != nil {
		t.Fatalf("reloadAllCerts (remove): %v", err)
	}
	expect("b.example.com", "b one")
	list, err := v.CLI().TLSCertListStructured()
	if err != nil {
		t.Fatalf("TLSCertListStructured: %v", err)
	}
	for _, entry := range list.Entries {
		if entry.CertificateID != "ns-b" {
			t.Errorf("certificate %q is still loaded: %+v", entry.CertificateID, entry)
		}
	}
}
