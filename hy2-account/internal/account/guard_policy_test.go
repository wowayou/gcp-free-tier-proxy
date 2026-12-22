package account

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestGuardPolicyMustMatchAndCoverPool(t *testing.T) {
	_, cfg, _, _ := testStore(t)
	stamp := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	g := GuardStatus{Month: "2026-12", Healthy: true, Used: 181 * GiB, Warn: 180 * GiB, Limit: 195 * GiB, Updated: stamp.Unix(), Services: []string{"sing-box", "hysteria-server", "hy2-subscription"}}
	must(t, writeJSON(cfg.GuardStatusFile, g, 0644))
	check := func(allow bool) {
		t.Helper()
		if _, err := cfg.ReadGuard(stamp); (err == nil) != allow {
			t.Fatalf("allow=%v err=%v", allow, err)
		}
	}
	check(false)
	cfg.QuotaPoolBytes = 180 * GiB
	cfg.GuardPolicyFile = filepath.Join(t.TempDir(), "approval")
	check(false)
	b := []byte("WARN_GIB=180\nLIMIT_GIB=195\n")
	must(t, os.WriteFile(cfg.GuardPolicyFile, b, 0644))
	check(true)
	for _, bad := range []string{"WARN_GIB=179\nLIMIT_GIB=195\n", "WARN_GIB=180\nLIMIT_GIB=194\n", string(b) + "LIMIT_GIB=195\n", ""} {
		must(t, os.WriteFile(cfg.GuardPolicyFile, []byte(bad), 0644))
		check(false)
	}
	must(t, os.WriteFile(cfg.GuardPolicyFile, b, 0644))
	must(t, os.Chmod(cfg.GuardPolicyFile, 0666))
	check(false)
	must(t, os.Chmod(cfg.GuardPolicyFile, 0644))
	g.Warn = 170 * GiB
	g.Limit = 179 * GiB
	g.Used = 123 * GiB
	must(t, writeJSON(cfg.GuardStatusFile, g, 0644))
	must(t, os.WriteFile(cfg.GuardPolicyFile, []byte("WARN_GIB=170\nLIMIT_GIB=179\n"), 0644))
	check(false)
	cfg.QuotaPoolBytes = 150 * GiB
	check(true)
}
