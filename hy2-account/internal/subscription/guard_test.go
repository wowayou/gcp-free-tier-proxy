package subscription

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func guardDocument(now time.Time) map[string]any {
	return map[string]any{"month": now.In(billingLocation).Format("2006-01"), "used_bytes": int64(1), "limit_bytes": 180 * gib, "warn_bytes": 150 * gib, "updated": now.Unix(),
		"healthy": true, "blocked": false, "services": []string{"sing-box", "hysteria-server.service", "hy2-subscription"}}
}

func TestSubscriptionGuardRequiresCoverageFreshnessAndKnownData(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	cases := map[string]func(map[string]any){
		"blocked": func(v map[string]any) { v["blocked"] = true }, "unhealthy": func(v map[string]any) { v["healthy"] = false },
		"missing coverage": func(v map[string]any) { v["services"] = []string{"sing-box", "hysteria-server"} },
		"stale":            func(v map[string]any) { v["updated"] = now.Add(-181 * time.Second).Unix() },
		"future":           func(v map[string]any) { v["updated"] = now.Add(6 * time.Second).Unix() },
		"limit":            func(v map[string]any) { v["used_bytes"] = 180 * gib }, "negative": func(v map[string]any) { v["used_bytes"] = int64(-1) },
		"changed limit": func(v map[string]any) { v["limit_bytes"] = 179 * gib }, "wrong month": func(v map[string]any) { v["month"] = "2026-11" },
	}
	for _, key := range []string{"used_bytes", "limit_bytes", "warn_bytes", "updated", "healthy", "blocked"} {
		cases["missing "+key] = func(v map[string]any) { delete(v, key) }
	}
	path := filepath.Join(t.TempDir(), "guard.json")
	writePrivate(t, path, guardDocument(now))
	cfg := Config{GuardFile: path}
	if err := cfg.guardReady(now); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			v := guardDocument(now)
			mutate(v)
			writePrivate(t, path, v)
			if cfg.guardReady(now) == nil {
				t.Fatal("unsafe guard accepted")
			}
		})
	}
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if cfg.guardReady(now) == nil {
		t.Fatal("unknown guard became a permit")
	}
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, billingLocation)
	v := guardDocument(start.Add(-time.Second))
	writePrivate(t, path, v)
	if cfg.guardReady(start.Add(time.Second)) != nil || cfg.guardReady(start.Add(181*time.Second)) == nil {
		t.Fatal("guard rollover grace weakened/removed")
	}
}

func TestSubscriptionProcessExitsWhenGuardBecomesBlocked(t *testing.T) {
	now := time.Now()
	c, tokens := testConfig(t)
	cert := certificateFixture(t, c, now, []string{"rr.example.com"}, now.Add(-time.Hour), now.Add(48*time.Hour))
	c.GuardFile = filepath.Join(t.TempDir(), "guard.json")
	writePrivate(t, c.GuardFile, guardDocument(now))
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(healthyDocument(time.Now()))
	}))
	defer api.Close()
	c.StatusURL = api.URL + "/api/status"
	reserve, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := reserve.Addr().(*net.TCPAddr).Port
	reserve.Close()
	c.Listen = "127.0.0.1:" + strconv.Itoa(port)
	c.PublicOrigin = "https://rr.example.com:" + strconv.Itoa(port)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, c, false) }()
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(cert)
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "rr.example.com"}}}
	defer client.CloseIdleConnections()
	var response *http.Response
	for i := 0; i < 5; i++ {
		response, err = client.Get("https://127.0.0.1:" + strconv.Itoa(port) + "/sub/" + tokens[0])
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || response.StatusCode != 200 {
		t.Fatal("guarded fixture did not start")
	}
	response.Body.Close()
	v := guardDocument(time.Now())
	v["blocked"] = true
	writePrivate(t, c.GuardFile, v)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("guard shutdown did not report failure")
		}
	case <-time.After(8 * time.Second):
		t.Fatal("subscription did not stop within guard polling budget")
	}
}
