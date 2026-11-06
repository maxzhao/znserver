package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ZenNotes/znserver/internal/config"
)

func testPair(t *testing.T, after time.Time) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "notes.example"},
		DNSNames: []string{"notes.example"}, NotBefore: after.Add(-time.Hour), NotAfter: after,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	rawKey, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cert, path := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: rawKey}), 0600); err != nil {
		t.Fatal(err)
	}
	return cert, path
}

func TestNativeTLSPreflight(t *testing.T) {
	if cfg, err := serverTLSConfig(config.Config{}); cfg != nil || err != nil {
		t.Fatal("HTTP compatibility", err)
	}
	cert, key := testPair(t, time.Now().Add(time.Hour))
	for _, cfg := range []config.Config{{TLSCertFile: cert}, {TLSKeyFile: key}, {TLSCertFile: "missing", TLSKeyFile: key}} {
		if _, err := serverTLSConfig(cfg); err == nil {
			t.Fatal("invalid/partial TLS accepted")
		}
	}
	if cfg, err := serverTLSConfig(config.Config{TLSCertFile: cert, TLSKeyFile: key}); err != nil || len(cfg.Certificates) != 1 {
		t.Fatal(err)
	}
	loaded, _ := serverTLSConfig(config.Config{TLSCertFile: cert, TLSKeyFile: key})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil {
			t.Error("native request is not TLS")
		}
		w.WriteHeader(200)
	}))
	server.TLS = loaded
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	pemBytes, _ := os.ReadFile(cert)
	roots.AppendCertsFromPEM(pemBytes)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "notes.example"}}}
	response, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal(response.StatusCode)
	}
	_, wrongKey := testPair(t, time.Now().Add(time.Hour))
	if _, err := serverTLSConfig(config.Config{TLSCertFile: cert, TLSKeyFile: wrongKey}); err == nil {
		t.Fatal("mismatched key accepted")
	}
	expired, expiredKey := testPair(t, time.Now().Add(-time.Hour))
	if _, err := serverTLSConfig(config.Config{TLSCertFile: expired, TLSKeyFile: expiredKey}); err == nil {
		t.Fatal("expired certificate accepted")
	}
}
