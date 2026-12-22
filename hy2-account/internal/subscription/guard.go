package subscription

import (
	"example.com/gcp-free-tier-proxy/hy2-account/internal/guardpolicy"

	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"time"
)

const guardPollInterval = 5 * time.Second

// This gate only reads the existing atomic status file. A failure terminates
// this subscription process, never calls systemctl or touches proxy accounting.
func (c Config) guardReady(now time.Time) error {
	f, err := os.Open(c.GuardFile)
	if err != nil {
		return errors.New("subscription guard status unavailable")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 8193))
	var g struct {
		Month    string   `json:"month"`
		Used     *int64   `json:"used_bytes"`
		Limit    *int64   `json:"limit_bytes"`
		Warn     *int64   `json:"warn_bytes"`
		Updated  *int64   `json:"updated"`
		Healthy  *bool    `json:"healthy"`
		Blocked  *bool    `json:"blocked"`
		Services []string `json:"services"`
	}
	if err != nil || len(b) > 8192 || json.Unmarshal(b, &g) != nil || g.Used == nil || g.Limit == nil || g.Warn == nil || g.Updated == nil ||
		!isTrue(g.Healthy) || !isFalse(g.Blocked) || *g.Used < 0 || !guardpolicy.Matches(c.GuardPolicyFile, *g.Warn, *g.Limit) || *g.Used >= *g.Limit ||
		*g.Updated <= 0 || *g.Updated > now.Unix()+guardpolicy.FutureSeconds || now.Unix()-*g.Updated > guardpolicy.StaleSeconds {
		return errors.New("subscription guard status invalid or blocked")
	}
	local := now.In(billingLocation)
	month := local.Format("2006-01")
	start := time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, billingLocation)
	if g.Month != month && !(g.Month == start.Add(-time.Second).Format("2006-01") && *g.Updated < start.Unix() && now.Unix()-start.Unix() <= guardpolicy.StaleSeconds) {
		return errors.New("subscription guard month invalid")
	}
	covered := map[string]bool{}
	for _, name := range g.Services {
		covered[strings.TrimSuffix(name, ".service")] = true
	}
	if !covered["sing-box"] || !covered["hysteria-server"] || !covered["hy2-subscription"] {
		return errors.New("subscription process not covered by VM guard")
	}
	return nil
}
