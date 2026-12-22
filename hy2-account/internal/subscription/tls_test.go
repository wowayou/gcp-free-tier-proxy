package subscription

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func certificateFixture(t *testing.T, c Config, now time.Time, names []string, before, after time.Time) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "rr.example.com"}, DNSNames: names,
		NotBefore: before, NotAfter: after, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.Certificate, cert, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.Key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		t.Fatal(err)
	}
	return cert
}

func TestTLSCertificateSANValidityPairingAndReload(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for _, kind := range []string{"valid", "CN only", "wrong SAN", "future", "expired", "exact margin", "mismatched key"} {
		t.Run(kind, func(t *testing.T) {
			c, _ := testConfig(t)
			names, before, after := []string{"rr.example.com"}, now.Add(-time.Hour), now.Add(48*time.Hour)
			switch kind {
			case "CN only":
				names = nil
			case "wrong SAN":
				names = []string{"other.example.com"}
			case "future":
				before = now.Add(time.Hour)
			case "expired":
				after = now.Add(-time.Second)
			case "exact margin":
				after = now.Add(24 * time.Hour)
			}
			certificateFixture(t, c, now, names, before, after)
			if kind == "mismatched key" {
				other, _ := testConfig(t)
				certificateFixture(t, other, now, names, before, after)
				key, err := os.ReadFile(other.Key)
				if err != nil || os.WriteFile(c.Key, key, 0600) != nil {
					t.Fatal("key mismatch fixture failed")
				}
			}
			_, err := certificate(c, now, 24*time.Hour)
			if (kind == "valid") != (err == nil) {
				t.Fatal("TLS certificate validation result incorrect")
			}
		})
	}
	c, _ := testConfig(t)
	certificateFixture(t, c, now, []string{"rr.example.com"}, now.Add(-time.Hour), now.Add(48*time.Hour))
	first, err := certificate(c, now, 0)
	if err != nil {
		t.Fatal(err)
	}
	certificateFixture(t, c, now, []string{"rr.example.com"}, now.Add(-time.Hour), now.Add(72*time.Hour))
	second, err := certificate(c, now, 0)
	if err != nil || first.Leaf.SerialNumber.Cmp(second.Leaf.SerialNumber) == 0 {
		t.Fatal("newly published certificate was not reloaded")
	}
}

func TestPublicListenerNeedsExplicitApprovalBeforeBinding(t *testing.T) {
	for _, tc := range []struct {
		ip      string
		public  bool
		uid     int
		allowed bool
	}{{"127.0.0.1", false, 0, true}, {"::1", false, 1000, true}, {"0.0.0.0", false, 1000, false}, {"0.0.0.0", true, 0, false}, {"0.0.0.0", true, 1000, true}} {
		if (listenerPermission(net.ParseIP(tc.ip), tc.public, tc.uid) == nil) != tc.allowed {
			t.Fatal("listener permission failed to enforce public opt-in/non-root boundary")
		}
	}
	c, _ := testConfig(t)
	c.Listen = "0.0.0.0:18443"
	if err := Serve(context.Background(), c, false); err == nil || !strings.Contains(err.Error(), "--allow-public-listen") {
		t.Fatal("public listener did not fail closed before certificate/network operations")
	}
}

func TestLoopbackHTTPSSubscriptionAndCancellation(t *testing.T) {
	now := time.Now()
	c, tokens := testConfig(t)
	// All certificates, credentials and listeners belong to this fixture.
	cert := certificateFixture(t, c, now, []string{"rr.example.com"}, now.Add(-time.Hour), now.Add(48*time.Hour))
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || user != c.StatusUser || password != c.StatusPassword || r.Method != http.MethodGet || r.URL.Path != "/api/status" {
			w.WriteHeader(403)
			return
		}
		_, _ = io.WriteString(w, encode(t, healthyDocument(time.Now())))
	}))
	defer upstream.Close()
	c.StatusURL = upstream.URL + "/api/status"
	reserve, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := reserve.Addr().(*net.TCPAddr).Port
	if err := reserve.Close(); err != nil {
		t.Fatal(err)
	}
	c.Listen = "127.0.0.1:" + strconv.Itoa(port)
	c.PublicOrigin = "https://rr.example.com:" + strconv.Itoa(port)
	if err := Check(c); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, c, false) }()
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(cert)
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "rr.example.com", MinVersion: tls.VersionTLS12}}}
	defer client.CloseIdleConnections()
	var response *http.Response
	for i := 0; i < 5; i++ {
		response, err = client.Get("https://127.0.0.1:" + strconv.Itoa(port) + "/sub/" + tokens[0] + "/uri")
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal("bounded loopback HTTPS startup failed")
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != 200 || !strings.HasPrefix(string(body), "hysteria2://") || response.Header.Get("Subscription-Userinfo") == "" {
		t.Fatal("verified local HTTPS request did not return the private subscription")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("subscription listener did not stop within its own cancellation budget")
	}
}

type countedConn struct {
	net.Conn
	closed atomic.Int64
}

func (c *countedConn) Close() error {
	c.closed.Add(1)
	return c.Conn.Close()
}

type fixtureListener struct {
	connections []net.Conn
}

func (l *fixtureListener) Accept() (net.Conn, error) {
	if len(l.connections) == 0 {
		return nil, net.ErrClosed
	}
	c := l.connections[0]
	l.connections = l.connections[1:]
	return c, nil
}
func (*fixtureListener) Close() error { return nil }
func (*fixtureListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 18443}
}

func TestConnectionLimitAndRepeatedCloseReleaseOnlyOnce(t *testing.T) {
	first, peer1 := net.Pipe()
	second, peer2 := net.Pipe()
	defer peer1.Close()
	defer peer2.Close()
	counted := &countedConn{Conn: second}
	l := &limitedListener{Listener: &fixtureListener{connections: []net.Conn{first, counted}}, slots: make(chan struct{}, 1)}
	accepted, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) || counted.closed.Load() != 1 {
		t.Fatal("connection above the cap was not dropped before TLS/HTTP")
	}
	_ = accepted.Close()
	_ = accepted.Close()
	if len(l.slots) != 0 {
		t.Fatal("repeated connection close leaked/released the semaphore incorrectly")
	}
}
