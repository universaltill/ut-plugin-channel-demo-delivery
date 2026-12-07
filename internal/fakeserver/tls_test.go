//go:build !wasip1

package fakeserver

import (
	"crypto/tls"
	"crypto/x509"
	"testing"
	"time"
)

func TestSelfSignedCoversExactlyTheHosts(t *testing.T) {
	now := time.Now()
	hosts := []string{"api.sandbox.demo-delivery.example", "auth.sandbox.demo-delivery.example"}
	cert, caPEM, err := selfSigned(hosts, now)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(leaf.DNSNames) != 2 || leaf.DNSNames[0] != hosts[0] || leaf.DNSNames[1] != hosts[1] || len(leaf.IPAddresses) != 0 {
		t.Fatalf("SANs must be exactly the two hosts, got %v %v", leaf.DNSNames, leaf.IPAddresses)
	}
	if got := leaf.NotAfter.Sub(leaf.NotBefore); got < 24*time.Hour || got > 26*time.Hour {
		t.Fatalf("validity %v", got)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("ca pem")
	}
	for _, h := range hosts {
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: h, Roots: pool, CurrentTime: now}); err != nil {
			t.Fatalf("%s: %v", h, err)
		}
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "evil.example", Roots: pool, CurrentTime: now}); err == nil {
		t.Fatal("another name must not verify")
	}
	_ = tls.Certificate{}
}
