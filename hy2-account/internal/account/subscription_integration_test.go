package account

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.com/gcp-free-tier-proxy/hy2-account/internal/subscription"
)

// Exercise the actual cached page API, not a hand-written status fixture. The
// subscription component remains outside accountd and has no store/admin API.
func TestSubscriptionReadsExistingPageAPIWithoutLedgerMutations(t *testing.T) {
	s, cfg, secrets, _ := testStore(t)
	now := time.Now()
	must(t, s.Apply("generation-1", Snapshot{Traffic: map[string]Counter{}, Online: map[string]int{}}, now))
	healthyGuard(t, cfg, now, false)
	cfg.Certificate, _ = testCertificate(t, t.TempDir())
	collector := &Collector{Store: s, API: &fakeAPI{}, Generation: func() (string, error) { return "generation-1", nil }}
	d := NewDaemon(s, collector, cfg, secrets)
	must(t, d.publish(now))
	server := httptest.NewServer(http.HandlerFunc(d.PageHandler))
	defer server.Close()
	password, err := s.Export("owner")
	must(t, err)
	token := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	hash := sha256.Sum256([]byte(token))
	c := subscription.Config{Listen: "127.0.0.1:18443", PublicOrigin: "https://rr.example.com:18443", Certificate: cfg.Certificate, Key: cfg.Certificate + ".unused",
		StatusURL: server.URL + "/api/status", StatusUser: secrets.PageUser, StatusPassword: secrets.PagePassword,
		Accounts: []subscription.Account{{Name: "owner", TokenSHA256: hex.EncodeToString(hash[:]), Node: subscription.Node{Type: "hysteria2", Tag: "hy2-owner",
			Server: cfg.Server, ServerPort: cfg.Port, Password: password, TLS: subscription.NodeTLS{Enabled: true, ServerName: cfg.SNI}}}}}
	h, err := subscription.NewHandler(c)
	must(t, err)
	before, err := s.Meta()
	must(t, err)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sub/"+token+"/uri", nil))
	if w.Code != 200 || w.Header().Get("Subscription-Userinfo") != "upload=0; download=0; total=1000000" || !strings.Contains(w.Body.String(), password) || strings.Contains(w.Body.String(), strings.Repeat("f", 32)) {
		t.Fatal("subscription does not match the actual read-only page API")
	}
	after, err := s.Meta()
	must(t, err)
	if before != after {
		t.Fatal("subscription refresh mutated accounting metadata")
	}
	var sessions, audit int
	must(t, s.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions))
	must(t, s.db.QueryRow(`SELECT COUNT(*) FROM audit WHERE action LIKE '%subscription%'`).Scan(&audit))
	if sessions != 0 || audit != 0 || len(collector.API.(*fakeAPI).calls) != 0 {
		t.Fatal("read-only subscription issued sessions, performed accounting writes or kicked users")
	}
}
