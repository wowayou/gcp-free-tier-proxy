package subscription

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPolicyAppliesToBothSubscriptionGates(t *testing.T) {
	now := time.Now()
	d := t.TempDir()
	c := Config{GuardFile: filepath.Join(d, "status"), GuardPolicyFile: filepath.Join(d, "approval")}
	v := healthyDocument(now)
	g := guardDocument(now)
	v["vm"] = g
	g["limit_bytes"] = 195 * gib
	g["warn_bytes"] = 180 * gib
	check := func(allow bool) {
		t.Helper()
		writePrivate(t, c.GuardFile, g)
		var doc statusDocument
		if err := json.Unmarshal([]byte(encode(t, v)), &doc); err != nil {
			t.Fatal(err)
		}
		_, e := doc.account("owner", now, c.GuardPolicyFile)
		if (e == nil) != allow || (c.guardReady(now) == nil) != allow {
			t.Fatalf("API and file must both enforce allow=%v", allow)
		}
	}
	check(false)
	if err := os.WriteFile(c.GuardPolicyFile, []byte("WARN_GIB=180\nLIMIT_GIB=195\n"), 0644); err != nil {
		t.Fatal(err)
	}
	check(true)
	g["warn_bytes"] = 150 * gib
	check(false)
	g["warn_bytes"] = 180 * gib
	g["used_bytes"] = 195 * gib
	check(false)
	g["used_bytes"] = 1
	g["services"] = []string{"sing-box", "hysteria-server"}
	check(false)
}
