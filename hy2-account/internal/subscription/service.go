package subscription

import (
	"example.com/gcp-free-tier-proxy/hy2-account/internal/guardpolicy"

	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	_ "time/tzdata"
)

const (
	maxStatusBytes    = 1 << 20
	maxResponseBytes  = 8 << 10
	requestsPerMinute = 30
	cacheLifetime     = 5 * time.Second
	requestTimeout    = 2 * time.Second
)

var billingLocation = func() *time.Location {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		panic("embedded billing timezone unavailable")
	}
	return loc
}()

var errUnavailable = errors.New("subscription data unavailable")
var errGone = errors.New("subscription account unavailable")

// Pointers distinguish a legitimate zero/false from missing or null data. Only
// this narrow projection is read; the source API still requires its independent
// page credentials. No raw status document is returned to a subscriber.
type usage struct {
	Name       string `json:"name"`
	Quota      *int64 `json:"quota_bytes"`
	Tx         *int64 `json:"tx"`
	Rx         *int64 `json:"rx"`
	Adjustment *int64 `json:"conservative_adjustment"`
	Used       *int64 `json:"used_bytes"`
	Remaining  *int64 `json:"remaining_bytes"`
	Disabled   *bool  `json:"disabled"`
	Revoked    *bool  `json:"revoked"`
}

type statusDocument struct {
	Month      string `json:"month"`
	Accounting struct {
		LastSample *int64 `json:"last_sample"`
		Review     *bool  `json:"review"`
		Hold       *bool  `json:"hold"`
	} `json:"accounting"`
	Users            []usage `json:"users"`
	Healthy          *bool   `json:"healthy"`
	AuthAllowed      *bool   `json:"authentication_allowed"`
	CoreLive         *bool   `json:"core_live"`
	HealthBlocked    *bool   `json:"shared_health_blocked"`
	DataError        string  `json:"data_error"`
	GuardError       *string `json:"vm_error"`
	StatsError       *string `json:"stats_error"`
	CertificateError *string `json:"certificate_error"`
	Guard            struct {
		Used     *int64   `json:"used_bytes"`
		Limit    *int64   `json:"limit_bytes"`
		Warn     *int64   `json:"warn_bytes"`
		Updated  *int64   `json:"updated"`
		Blocked  *bool    `json:"blocked"`
		Healthy  *bool    `json:"healthy"`
		Services []string `json:"services"`
	} `json:"vm"`
}

func isTrue(p *bool) bool    { return p != nil && *p }
func isFalse(p *bool) bool   { return p != nil && !*p }
func isEmpty(p *string) bool { return p != nil && *p == "" }

func (v statusDocument) account(name string, now time.Time, policy string) (usage, error) {
	m := v.Accounting
	g := v.Guard
	if v.Month != now.In(billingLocation).Format("2006-01") || v.DataError != "" || !isEmpty(v.GuardError) || !isEmpty(v.StatsError) || !isEmpty(v.CertificateError) ||
		!isTrue(v.Healthy) || !isTrue(v.AuthAllowed) || !isTrue(v.CoreLive) || !isFalse(v.HealthBlocked) || !isFalse(m.Review) || !isFalse(m.Hold) ||
		m.LastSample == nil || *m.LastSample <= 0 || *m.LastSample > now.UnixNano() || now.UnixNano()-*m.LastSample > int64(30*time.Second) ||
		g.Updated == nil || *g.Updated <= 0 || *g.Updated > now.Unix()+guardpolicy.FutureSeconds || now.Unix()-*g.Updated > guardpolicy.StaleSeconds || !isFalse(g.Blocked) || !isTrue(g.Healthy) ||
		g.Used == nil || g.Limit == nil || *g.Used < 0 || *g.Limit <= 0 || (policy == "" && *g.Limit > guardpolicy.LegacyLimit) || (policy != "" && (g.Warn == nil || !guardpolicy.Matches(policy, *g.Warn, *g.Limit))) || *g.Used >= *g.Limit || len(v.Users) == 0 || len(v.Users) > 32 {
		return usage{}, errUnavailable
	}
	covered := map[string]bool{}
	for _, s := range g.Services {
		covered[strings.TrimSuffix(s, ".service")] = true
	}
	if !covered["sing-box"] || !covered["hysteria-server"] || (policy != "" && !covered["hy2-subscription"]) {
		return usage{}, errUnavailable
	}
	var selected *usage
	for i := range v.Users {
		if v.Users[i].Name == name {
			if selected != nil {
				return usage{}, errUnavailable
			}
			selected = &v.Users[i]
		}
	}
	// Names are permanently reserved by the existing ledger, even after a
	// rename/revoke. A renamed account fails closed, never maps to another user.
	if selected == nil || isTrue(selected.Revoked) {
		return usage{}, errGone
	}
	u := *selected
	if u.Quota == nil || *u.Quota <= 0 || u.Tx == nil || u.Rx == nil || u.Adjustment == nil || u.Used == nil || u.Remaining == nil || u.Disabled == nil || u.Revoked == nil ||
		*u.Tx < 0 || *u.Rx < 0 || *u.Adjustment < 0 || *u.Tx > math.MaxInt64-*u.Rx || *u.Tx+*u.Rx > math.MaxInt64-*u.Adjustment {
		return usage{}, errUnavailable
	}
	used := *u.Tx + *u.Rx + *u.Adjustment
	if used != *u.Used || *u.Remaining != max(0, *u.Quota-used) {
		return usage{}, errUnavailable
	}
	return u, nil
}

type Handler struct {
	config Config
	client *http.Client
	now    func() time.Time
	slots  chan struct{}
	rateMu sync.Mutex
	start  time.Time
	count  int

	cacheMu  sync.Mutex
	cached   statusDocument
	cacheAt  time.Time
	cacheErr error
}

func NewHandler(c Config) (*Handler, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &Handler{config: c, now: time.Now, slots: make(chan struct{}, 4), client: &http.Client{
		Timeout:       requestTimeout,
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true, MaxConnsPerHost: 1, ResponseHeaderTimeout: requestTimeout},
		CheckRedirect: func(*http.Request, []*http.Request) error { return errUnavailable },
	}}, nil
}

func (h *Handler) allowed(now time.Time) bool {
	h.rateMu.Lock()
	defer h.rateMu.Unlock()
	if h.start.IsZero() || now.Sub(h.start) >= time.Minute {
		h.start, h.count = now, 0
	}
	if h.count >= requestsPerMinute {
		return false
	}
	h.count++
	return true
}

func (h *Handler) status(ctx context.Context, now time.Time) (statusDocument, error) {
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()
	if !h.cacheAt.IsZero() && now.Sub(h.cacheAt) >= 0 && now.Sub(h.cacheAt) < cacheLifetime {
		return h.cached, h.cacheErr
	}
	// A failed refresh invalidates the old document. Failures also receive a
	// short backoff: concurrent subscriber refreshes cannot hammer accountd.
	h.cached, h.cacheErr = statusDocument{}, errUnavailable
	defer func() { h.cacheAt = h.now() }()
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, h.config.StatusURL, nil)
	if err != nil {
		return h.cached, h.cacheErr
	}
	r.SetBasicAuth(h.config.StatusUser, h.config.StatusPassword)
	resp, err := h.client.Do(r)
	if err != nil {
		return h.cached, h.cacheErr
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return h.cached, h.cacheErr
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxStatusBytes+1))
	if err != nil || len(b) > maxStatusBytes || json.Unmarshal(b, &h.cached) != nil {
		h.cached = statusDocument{}
		return h.cached, h.cacheErr
	}
	h.cacheErr = nil
	return h.cached, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
	if !h.allowed(h.now()) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "rate limited", http.StatusTooManyRequests)
		return
	}
	if r.Method != http.MethodGet || r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.RawPath != "" || r.ContentLength != 0 {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(r.URL.Path, "/")
	format := "base64"
	if len(parts) == 4 {
		format = parts[3]
	}
	if (len(parts) != 3 && len(parts) != 4) || parts[0] != "" || parts[1] != "sub" ||
		(format != "base64" && format != "uri" && format != "clash" && format != "sing-box") {
		http.NotFound(w, r)
		return
	}
	token := parts[2]
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) != 32 || base64.RawURLEncoding.EncodeToString(raw) != token {
		http.NotFound(w, r)
		return
	}
	hash := sha256.Sum256([]byte(token))
	var selected *Account
	for i := range h.config.Accounts {
		expected, _ := hex.DecodeString(h.config.Accounts[i].TokenSHA256)
		if subtle.ConstantTimeCompare(hash[:], expected) == 1 {
			selected = &h.config.Accounts[i]
		}
	}
	if selected == nil {
		http.NotFound(w, r)
		return
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	v, err := h.status(r.Context(), h.now())
	if err != nil {
		http.Error(w, "usage unavailable", http.StatusServiceUnavailable)
		return
	}
	u, err := v.account(selected.Name, h.now(), h.config.GuardPolicyFile)
	if err != nil {
		code := http.StatusServiceUnavailable
		if errors.Is(err, errGone) {
			code = http.StatusGone
		}
		http.Error(w, "usage unavailable", code)
		return
	}
	body, contentType, err := render(selected.Node, format)
	if err != nil || len(body) > maxResponseBytes {
		http.Error(w, "subscription unavailable", http.StatusServiceUnavailable)
		return
	}
	// The common header cannot represent a separate accounting adjustment.
	// Include it in download so upload+download equals the exact charged usage;
	// identify that convention in both the title and a separate response header.
	w.Header().Set("Subscription-Userinfo", "upload="+strconv.FormatInt(*u.Tx, 10)+"; download="+strconv.FormatInt(*u.Rx+*u.Adjustment, 10)+"; total="+strconv.FormatInt(*u.Quota, 10))
	w.Header().Set("Profile-Title", "base64:"+base64.StdEncoding.EncodeToString([]byte("HY2 "+selected.Name+" · 个人月额度（含补账）")))
	w.Header().Set("Profile-Update-Interval", "12")
	w.Header().Set("X-HY2-Billing-Month", v.Month)
	w.Header().Set("X-HY2-Conservative-Adjustment", strconv.FormatInt(*u.Adjustment, 10))
	state := "active"
	if *u.Used >= *u.Quota {
		state = "exhausted"
	}
	if *u.Disabled {
		state = "disabled"
	}
	w.Header().Set("X-HY2-Account-State", state)
	w.Header().Set("Content-Type", contentType)
	_, _ = w.Write(body)
}

func render(n Node, format string) ([]byte, string, error) {
	if format == "base64" || format == "uri" {
		u := url.URL{Scheme: "hysteria2", User: url.User(n.Password), Host: net.JoinHostPort(n.Server, strconv.Itoa(n.ServerPort)),
			Path: "/", RawQuery: url.Values{"sni": {n.TLS.ServerName}, "insecure": {"0"}}.Encode(), Fragment: n.Tag}
		body := u.String() + "\n"
		if format == "base64" {
			body = base64.StdEncoding.EncodeToString([]byte(body)) + "\n"
		}
		return []byte(body), "text/plain; charset=utf-8", nil
	}
	var value any
	if format == "clash" {
		// JSON is also valid YAML. This is a node-only Mihomo proxy-provider,
		// not a replacement for the user's existing groups or routing rules.
		value = map[string]any{"proxies": []any{map[string]any{"name": n.Tag, "type": "hysteria2", "server": n.Server,
			"port": n.ServerPort, "password": n.Password, "sni": n.TLS.ServerName, "skip-cert-verify": false, "udp": true}}}
	} else if format == "sing-box" {
		value = map[string]any{"outbounds": []Node{n}}
	} else {
		return nil, "", errors.New("unsupported subscription format")
	}
	b, err := json.MarshalIndent(value, "", "  ")
	return append(b, '\n'), "application/json; charset=utf-8", err
}

func certificate(c Config, now time.Time, margin time.Duration) (*tls.Certificate, error) {
	pair, err := tls.LoadX509KeyPair(c.Certificate, c.Key)
	if err != nil || len(pair.Certificate) == 0 {
		return nil, errors.New("subscription TLS certificate/key unavailable")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	u, _ := url.Parse(c.PublicOrigin)
	if err != nil || leaf.VerifyHostname(u.Hostname()) != nil || now.Before(leaf.NotBefore) || !leaf.NotAfter.After(now.Add(margin)) {
		return nil, errors.New("subscription certificate SAN/validity check failed")
	}
	pair.Leaf = leaf
	return &pair, nil
}

func Check(c Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	_, err := certificate(c, time.Now(), 24*time.Hour)
	return err
}

func listenerPermission(ip net.IP, allowPublic bool, uid int) error {
	if ip.IsLoopback() {
		return nil
	}
	if !allowPublic {
		return errors.New("public subscription listener requires explicit --allow-public-listen approval")
	}
	if uid == 0 {
		return errors.New("public subscription listener must run as a dedicated non-root user")
	}
	return nil
}

// Serve owns only this listener. A public bind requires an explicit flag and
// non-root process; it never creates firewall rules or cloud resources.
func Serve(ctx context.Context, c Config, allowPublic bool) error {
	h, err := NewHandler(c)
	if err != nil {
		return err
	}
	ip, _, _ := address(c.Listen)
	if err := listenerPermission(ip, allowPublic, os.Geteuid()); err != nil {
		return err
	}
	if !ip.IsLoopback() && c.GuardFile == "" {
		return errors.New("public subscription listener requires the existing VM guard status file")
	}
	if c.GuardFile != "" {
		if err := c.guardReady(time.Now()); err != nil {
			return err
		}
	}
	if err := Check(c); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", c.Listen)
	if err != nil {
		return errors.New("cannot bind subscription listener")
	}
	defer listener.Close()
	bounded := &limitedListener{Listener: listener, slots: make(chan struct{}, 8)}
	tlsListener := tls.NewListener(bounded, &tls.Config{MinVersion: tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return certificate(c, time.Now(), 0) }})
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 3 * time.Second,
		WriteTimeout: 5 * time.Second, IdleTimeout: 3 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	srv.SetKeepAlivesEnabled(false)
	done := make(chan struct{})
	defer close(done)
	var guardFailed atomic.Bool
	go func() {
		var ticks <-chan time.Time
		if c.GuardFile != "" {
			ticker := time.NewTicker(guardPollInterval)
			defer ticker.Stop()
			ticks = ticker.C
		}
		for {
			select {
			case <-ctx.Done():
				_ = srv.Close()
				return
			case <-done:
				return
			case now := <-ticks:
				if c.guardReady(now) != nil {
					guardFailed.Store(true)
					_ = srv.Close()
					return
				}
			}
		}
	}()
	err = srv.Serve(tlsListener)
	if guardFailed.Load() {
		return errors.New("subscription stopped: VM guard unavailable, blocked or no longer covers this service")
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return errors.New("subscription listener stopped unexpectedly")
}

type limitedListener struct {
	net.Listener
	slots chan struct{}
}

func (l *limitedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.slots <- struct{}{}:
			return &limitedConn{Conn: c, release: func() { <-l.slots }}, nil
		default:
			_ = c.Close()
		}
	}
}

type limitedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}
