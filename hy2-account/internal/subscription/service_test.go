package subscription

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const gib int64 = 1 << 30

func testConfig(t *testing.T) (Config, []string) {
	t.Helper()
	root := t.TempDir()
	c := Config{Listen: "127.0.0.1:18443", PublicOrigin: "https://rr.example.com:18443", Certificate: filepath.Join(root, "cert.pem"), Key: filepath.Join(root, "key.pem"),
		StatusURL: "http://127.0.0.1:18082/api/status", StatusUser: "usage", StatusPassword: strings.Repeat("p", 43)}
	var tokens []string
	for i, name := range []string{"owner", "friend"} {
		token := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{byte(i + 1)}, 32))
		hash := sha256.Sum256([]byte(token))
		tokens = append(tokens, token)
		c.Accounts = append(c.Accounts, Account{Name: name, TokenSHA256: hex.EncodeToString(hash[:]), Node: Node{Type: "hysteria2", Tag: "hy2-" + name,
			Server: "rr.example.com", ServerPort: 443, Password: strings.Repeat(string(rune('a'+i)), 32), TLS: NodeTLS{Enabled: true, ServerName: "rr.example.com"}}})
	}
	return c, tokens
}

func healthyDocument(now time.Time) map[string]any {
	return map[string]any{
		"month":      now.In(billingLocation).Format("2006-01"),
		"accounting": map[string]any{"last_sample": now.UnixNano(), "review": false, "hold": false},
		"healthy":    true, "authentication_allowed": true, "core_live": true, "shared_health_blocked": false,
		"vm_error": "", "stats_error": "", "certificate_error": "",
		"vm": map[string]any{"used_bytes": 6 * gib, "limit_bytes": 180 * gib, "updated": now.Unix(), "blocked": false, "healthy": true,
			"services": []string{"sing-box.service", "hysteria-server"}},
		"users": []any{
			map[string]any{"name": "owner", "quota_bytes": 120 * gib, "tx": 2 * gib, "rx": 3 * gib, "conservative_adjustment": gib,
				"used_bytes": 6 * gib, "remaining_bytes": 114 * gib, "disabled": false, "revoked": false},
			map[string]any{"name": "friend", "quota_bytes": 30 * gib, "tx": int64(0), "rx": int64(0), "conservative_adjustment": int64(0),
				"used_bytes": int64(0), "remaining_bytes": 30 * gib, "disabled": false, "revoked": false},
		},
	}
}

func owner(doc map[string]any) map[string]any { return doc["users"].([]any)[0].(map[string]any) }
func meta(doc map[string]any) map[string]any  { return doc["accounting"].(map[string]any) }
func guard(doc map[string]any) map[string]any { return doc["vm"].(map[string]any) }

func encode(t *testing.T, value any) string {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type upstream struct {
	mu    sync.Mutex
	body  string
	code  int
	calls atomic.Int64
}

func (u *upstream) set(body string, code int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.body, u.code = body, code
}

func fixture(t *testing.T, doc map[string]any, now time.Time) (*Handler, []string, *upstream) {
	t.Helper()
	c, tokens := testConfig(t)
	u := &upstream{body: encode(t, doc), code: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.calls.Add(1)
		user, password, ok := r.BasicAuth()
		if !ok || user != c.StatusUser || password != c.StatusPassword || r.Method != http.MethodGet || r.URL.Path != "/api/status" || r.URL.RawQuery != "" {
			t.Error("upstream request did not use the existing read-only page API")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		u.mu.Lock()
		body, code := u.body, u.code
		u.mu.Unlock()
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	c.StatusURL = srv.URL + "/api/status"
	h, err := NewHandler(c)
	if err != nil {
		t.Fatal(err)
	}
	h.now = func() time.Time { return now }
	return h, tokens, u
}

func request(h *Handler, method, path string, body io.Reader) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, body))
	return w
}

func noDisclosure(t *testing.T, h *Handler, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Header().Get("Subscription-Userinfo") != "" {
		t.Fatal("failure published a quota/usage header")
	}
	for _, secret := range []string{h.config.StatusPassword, h.config.Accounts[0].Node.Password, h.config.Accounts[1].Node.Password} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatal("failure disclosed private data")
		}
	}
}

func TestSubscriptionFormatsIsolationAndExactAdjustedUsage(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	h, tokens, u := fixture(t, healthyDocument(now), now)
	for _, format := range []string{"", "/uri", "/clash", "/sing-box"} {
		t.Run(format, func(t *testing.T) {
			w := request(h, http.MethodGet, "/sub/"+tokens[0]+format, nil)
			if w.Code != http.StatusOK {
				t.Fatal(w.Code)
			}
			want := "upload=" + strconv.FormatInt(2*gib, 10) + "; download=" + strconv.FormatInt(4*gib, 10) + "; total=" + strconv.FormatInt(120*gib, 10)
			if w.Header().Get("Subscription-Userinfo") != want || w.Header().Get("X-HY2-Conservative-Adjustment") != strconv.FormatInt(gib, 10) || w.Header().Get("X-HY2-Billing-Month") != "2026-12" {
				t.Fatal("subscription did not preserve exact charged bytes")
			}
			if strings.Contains(w.Header().Get("Subscription-Userinfo"), "expire=") || w.Header().Get("Profile-Update-Interval") != "12" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
				t.Fatal("unsafe expiry, refresh or caching metadata")
			}
			body := w.Body.Bytes()
			if format == "" {
				var err error
				body, err = base64.StdEncoding.DecodeString(strings.TrimSpace(string(body)))
				if err != nil {
					t.Fatal(err)
				}
			}
			if strings.Contains(string(body), h.config.Accounts[1].Node.Password) || strings.Contains(string(body), h.config.StatusPassword) || strings.Contains(string(body), "remaining_bytes") {
				t.Fatal("subscription exposed another account or the raw status API")
			}
			if format == "" || format == "/uri" {
				link, err := url.Parse(strings.TrimSpace(string(body)))
				if err != nil || link.Scheme != "hysteria2" || link.User.Username() != h.config.Accounts[0].Node.Password || link.Query().Get("sni") != "rr.example.com" || link.Query().Get("insecure") != "0" || link.Fragment != "hy2-owner" {
					t.Fatal("invalid or insecure URI subscription")
				}
			} else {
				var value map[string]any
				if json.Unmarshal(body, &value) != nil || len(value) != 1 {
					t.Fatal("subscription unexpectedly replaced the client routing/profile")
				}
				key := "outbounds"
				if format == "/clash" {
					key = "proxies"
				}
				nodes := value[key].([]any)
				if len(nodes) != 1 {
					t.Fatal("unexpected node count")
				}
				node := nodes[0].(map[string]any)
				if node["password"] != h.config.Accounts[0].Node.Password || node["type"] != "hysteria2" || node["network"] != nil {
					t.Fatal("wrong credential, protocol or TCP-only restriction")
				}
				if format == "/clash" && (node["skip-cert-verify"] != false || node["udp"] != true) {
					t.Fatal("Mihomo node weakened TLS or UDP support")
				}
				if format == "/sing-box" && node["tls"].(map[string]any)["insecure"] != false {
					t.Fatal("sing-box node weakened TLS")
				}
			}
		})
	}
	w := request(h, http.MethodGet, "/sub/"+tokens[1]+"/uri", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), h.config.Accounts[1].Node.Password) || strings.Contains(w.Body.String(), h.config.Accounts[0].Node.Password) ||
		w.Header().Get("Subscription-Userinfo") != "upload=0; download=0; total="+strconv.FormatInt(30*gib, 10) {
		t.Fatal("friend subscription leaked owner data or hid legitimate zero usage")
	}
	if u.calls.Load() != 1 {
		t.Fatal("format/account refreshes bypassed shared bounded read cache")
	}
}

func TestInvalidTokensRoutesAndMethodsNeverReachUpstream(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	h, tokens, u := fixture(t, healthyDocument(now), now)
	for _, path := range []string{"/", "/api/status", "/admin", "/sub/invalid", "/sub/" + strings.Repeat("x", 43), "/sub/" + tokens[0] + "?format=clash", "/sub/" + tokens[0] + "?",
		"/sub/" + tokens[0] + "/other", "/sub/" + tokens[0] + "/uri/extra", "/sub/%" + hex.EncodeToString([]byte(tokens[0][:1])) + tokens[0][1:]} {
		w := request(h, http.MethodGet, path, nil)
		if w.Code != http.StatusNotFound {
			t.Fatal("invalid route accepted", w.Code)
		}
		noDisclosure(t, h, w)
	}
	for _, method := range []string{http.MethodPost, http.MethodHead, http.MethodPut} {
		w := request(h, method, "/sub/"+tokens[0], nil)
		if w.Code != http.StatusNotFound {
			t.Fatal("non-GET subscription accepted")
		}
		noDisclosure(t, h, w)
	}
	w := request(h, http.MethodGet, "/sub/"+tokens[0], strings.NewReader("unexpected body"))
	if w.Code != http.StatusNotFound || u.calls.Load() != 0 {
		t.Fatal("invalid request invoked the account backend")
	}
}

func TestUnknownStaleAndInconsistentDataFailClosed(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	cases := map[string]func(map[string]any){
		"review":                 func(v map[string]any) { meta(v)["review"] = true },
		"hold":                   func(v map[string]any) { meta(v)["hold"] = true },
		"old sample":             func(v map[string]any) { meta(v)["last_sample"] = now.Add(-31 * time.Second).UnixNano() },
		"future sample":          func(v map[string]any) { meta(v)["last_sample"] = now.Add(time.Second).UnixNano() },
		"zero sample":            func(v map[string]any) { meta(v)["last_sample"] = int64(0) },
		"wrong month":            func(v map[string]any) { v["month"] = "2026-11" },
		"unhealthy":              func(v map[string]any) { v["healthy"] = false },
		"auth closed":            func(v map[string]any) { v["authentication_allowed"] = false },
		"core absent":            func(v map[string]any) { v["core_live"] = false },
		"health latch":           func(v map[string]any) { v["shared_health_blocked"] = true },
		"ledger error":           func(v map[string]any) { v["data_error"] = "private incident details must not be echoed" },
		"statistics error":       func(v map[string]any) { v["stats_error"] = "unavailable" },
		"certificate error":      func(v map[string]any) { v["certificate_error"] = "unavailable" },
		"guard error":            func(v map[string]any) { v["vm_error"] = "unavailable" },
		"stale guard":            func(v map[string]any) { guard(v)["updated"] = now.Add(-181 * time.Second).Unix() },
		"future guard":           func(v map[string]any) { guard(v)["updated"] = now.Add(6 * time.Second).Unix() },
		"blocked guard":          func(v map[string]any) { guard(v)["blocked"] = true },
		"unhealthy guard":        func(v map[string]any) { guard(v)["healthy"] = false },
		"guard limit":            func(v map[string]any) { guard(v)["used_bytes"] = 180 * gib },
		"missing guard coverage": func(v map[string]any) { guard(v)["services"] = []string{"sing-box"} },
		"negative upload":        func(v map[string]any) { owner(v)["tx"] = int64(-1) },
		"negative download":      func(v map[string]any) { owner(v)["rx"] = int64(-1) },
		"negative adjustment":    func(v map[string]any) { owner(v)["conservative_adjustment"] = int64(-1) },
		"zero quota":             func(v map[string]any) { owner(v)["quota_bytes"] = int64(0) },
		"wrong used":             func(v map[string]any) { owner(v)["used_bytes"] = int64(0) },
		"wrong remaining":        func(v map[string]any) { owner(v)["remaining_bytes"] = int64(0) },
		"sum overflow":           func(v map[string]any) { owner(v)["tx"], owner(v)["rx"] = int64(math.MaxInt64), int64(1) },
		"adjustment overflow": func(v map[string]any) {
			owner(v)["tx"], owner(v)["rx"], owner(v)["conservative_adjustment"] = int64(0), int64(math.MaxInt64), int64(1)
		},
		"duplicate account": func(v map[string]any) { v["users"] = []any{owner(v), owner(v)} },
		"null users":        func(v map[string]any) { v["users"] = nil },
	}
	for _, key := range []string{"quota_bytes", "tx", "rx", "conservative_adjustment", "used_bytes", "remaining_bytes", "disabled", "revoked"} {
		cases["missing user "+key] = func(v map[string]any) { delete(owner(v), key) }
		cases["null user "+key] = func(v map[string]any) { owner(v)[key] = nil }
	}
	for _, key := range []string{"healthy", "authentication_allowed", "core_live", "shared_health_blocked", "vm_error", "stats_error", "certificate_error", "accounting", "vm", "users"} {
		cases["missing root "+key] = func(v map[string]any) { delete(v, key) }
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			v := healthyDocument(now)
			mutate(v)
			h, tokens, _ := fixture(t, v, now)
			w := request(h, http.MethodGet, "/sub/"+tokens[0]+"/uri", nil)
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("unknown/unsafe data did not fail closed: %d", w.Code)
			}
			noDisclosure(t, h, w)
		})
	}
}

func TestDisabledExhaustedRevokedRenamedAndMonthlyGrant(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for _, state := range []string{"disabled", "exhausted", "revoked", "renamed", "monthly grant"} {
		t.Run(state, func(t *testing.T) {
			v := healthyDocument(now)
			switch state {
			case "disabled":
				owner(v)["disabled"] = true
			case "exhausted":
				owner(v)["quota_bytes"], owner(v)["remaining_bytes"] = 5*gib, int64(0)
			case "revoked":
				owner(v)["revoked"] = true
			case "renamed":
				owner(v)["name"] = "new-name"
			case "monthly grant":
				owner(v)["quota_bytes"], owner(v)["remaining_bytes"] = 125*gib, 119*gib
			}
			h, tokens, _ := fixture(t, v, now)
			w := request(h, http.MethodGet, "/sub/"+tokens[0]+"/uri", nil)
			if state == "revoked" || state == "renamed" {
				if w.Code != http.StatusGone {
					t.Fatal("retired/missing account subscription not revoked")
				}
				noDisclosure(t, h, w)
				return
			}
			if w.Code != http.StatusOK {
				t.Fatal(w.Code)
			}
			if state != "monthly grant" && w.Header().Get("X-HY2-Account-State") != state {
				t.Fatal("subscription misrepresented account state")
			}
			if state == "monthly grant" && !strings.HasSuffix(w.Header().Get("Subscription-Userinfo"), "total="+strconv.FormatInt(125*gib, 10)) {
				t.Fatal("subscription ignored the current effective quota")
			}
		})
	}
}

func TestCacheRefreshFailureBackoffAndFreshness(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	h, tokens, u := fixture(t, healthyDocument(now), now)
	h.now = func() time.Time { return now }
	path := "/sub/" + tokens[0]
	if request(h, http.MethodGet, path, nil).Code != 200 {
		t.Fatal("initial subscription failed")
	}
	u.set("private backend error", 500)
	now = now.Add(6 * time.Second)
	w := request(h, http.MethodGet, path, nil)
	if w.Code != 503 || u.calls.Load() != 2 {
		t.Fatal("failed refresh reused the last successful subscription")
	}
	noDisclosure(t, h, w)
	now = now.Add(time.Second)
	if request(h, http.MethodGet, path, nil).Code != 503 || u.calls.Load() != 2 {
		t.Fatal("failed refresh was retried without backoff")
	}
	now = now.Add(5 * time.Second)
	u.set(encode(t, healthyDocument(now)), 200)
	if request(h, http.MethodGet, path, nil).Code != 200 || u.calls.Load() != 3 {
		t.Fatal("bounded read refresh did not recover")
	}

	v := healthyDocument(now)
	meta(v)["last_sample"] = now.Add(-29 * time.Second).UnixNano()
	h, tokens, u = fixture(t, v, now)
	h.now = func() time.Time { return now }
	if request(h, http.MethodGet, "/sub/"+tokens[0], nil).Code != 200 {
		t.Fatal("fresh edge sample rejected")
	}
	now = now.Add(2 * time.Second)
	w = request(h, http.MethodGet, "/sub/"+tokens[0], nil)
	if w.Code != 503 || u.calls.Load() != 1 {
		t.Fatal("cached document bypassed the sample freshness check")
	}
	noDisclosure(t, h, w)
}

func TestBillingMonthChangeDoesNotInventNewMonthBalance(t *testing.T) {
	now := time.Date(2026, 12, 31, 23, 59, 59, 0, billingLocation)
	h, tokens, u := fixture(t, healthyDocument(now), now)
	h.now = func() time.Time { return now }
	if request(h, http.MethodGet, "/sub/"+tokens[0], nil).Code != 200 {
		t.Fatal("previous month subscription failed")
	}
	now = now.Add(2 * time.Second)
	w := request(h, http.MethodGet, "/sub/"+tokens[0], nil)
	if w.Code != 503 || u.calls.Load() != 1 {
		t.Fatal("old document was presented as a refreshed new-month balance")
	}
	noDisclosure(t, h, w)
}

func TestUpstreamMalformedOversizedAndRedirectResponses(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for _, body := range []string{"null", "{}", "{invalid", "{} {}", strings.Repeat(" ", maxStatusBytes+1)} {
		h, tokens, u := fixture(t, healthyDocument(now), now)
		u.set(body, 200)
		w := request(h, http.MethodGet, "/sub/"+tokens[0], nil)
		if w.Code != 503 {
			t.Fatal("malformed or oversized upstream was accepted")
		}
		noDisclosure(t, h, w)
	}
	var redirected atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Add(1) }))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 302) }))
	defer source.Close()
	c, tokens := testConfig(t)
	c.StatusURL = source.URL + "/api/status"
	h, err := NewHandler(c)
	if err != nil {
		t.Fatal(err)
	}
	w := request(h, http.MethodGet, "/sub/"+tokens[0], nil)
	if w.Code != 503 || redirected.Load() != 0 {
		t.Fatal("upstream redirect followed or credentials forwarded")
	}
	noDisclosure(t, h, w)
}

func TestRequestConcurrencyAndGlobalBudget(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	h, tokens, u := fixture(t, healthyDocument(now), now)
	for i := 0; i < cap(h.slots); i++ {
		h.slots <- struct{}{}
	}
	w := request(h, http.MethodGet, "/sub/"+tokens[0], nil)
	if w.Code != 503 || u.calls.Load() != 0 {
		t.Fatal("subscription concurrency cap bypassed")
	}
	for i := 0; i < cap(h.slots); i++ {
		<-h.slots
	}
	h, _, u = fixture(t, healthyDocument(now), now)
	h.now = func() time.Time { return now }
	for i := 0; i < requestsPerMinute; i++ {
		if request(h, http.MethodGet, "/invalid", nil).Code != 404 {
			t.Fatal("unexpected early budget rejection")
		}
	}
	if request(h, http.MethodGet, "/invalid", nil).Code != 429 || u.calls.Load() != 0 {
		t.Fatal("unauthenticated requests bypassed the global budget")
	}
	now = now.Add(time.Minute)
	if request(h, http.MethodGet, "/invalid", nil).Code != 404 {
		t.Fatal("bounded request window did not reset")
	}
}

func TestURIEncodingAndUnsupportedFormat(t *testing.T) {
	c, _ := testConfig(t)
	n := c.Accounts[0].Node
	n.Password = strings.Repeat("p", 24) + "@:/?#% 中文"
	b, _, err := render(n, "uri")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(strings.TrimSpace(string(b)))
	if err != nil || u.User.Username() != n.Password || u.Fragment != n.Tag || u.Query().Get("insecure") != "0" {
		t.Fatal("special credential characters corrupted the URI")
	}
	if _, _, err := render(n, "unknown"); err == nil {
		t.Fatal("unknown format accepted")
	}
}

func TestConcurrentRefreshesShareOneReadOnlyRequest(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	h, tokens, u := fixture(t, healthyDocument(now), now)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if request(h, http.MethodGet, "/sub/"+tokens[0], nil).Code != 200 {
				t.Error("bounded concurrent request failed")
			}
		}()
	}
	wg.Wait()
	if u.calls.Load() != 1 {
		t.Fatal("parallel refreshes duplicated backend reads")
	}
	if h.client.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("loopback request inherited environment proxy settings")
	}
}

func TestCancelledRequestNeverPublishesCredentials(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	h, tokens, _ := fixture(t, healthyDocument(now), now)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequest(http.MethodGet, "/sub/"+tokens[0], nil).WithContext(ctx)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 503 {
		t.Fatal("cancelled upstream request was treated as successful")
	}
	noDisclosure(t, h, w)
}
