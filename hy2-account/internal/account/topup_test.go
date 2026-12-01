package account

import (
	"errors"
	"math"
	"os"
	"strings"
	"testing"
	"time"
)

func i64ptr(n int64) *int64 { return &n }
func fixtureBilling(now time.Time, n int64) *BillingEstimate {
	return &BillingEstimate{Remaining: n, AsOf: now.Unix(), VMAtThrough: i64ptr(0), Reserve: i64ptr(0)}
}
func TestMonthlyGrantCeiling(t *testing.T) {
	now := time.Date(2026, 11, 28, 1, 2, 3, 0, time.UTC)
	month, _ := billingTime(now)
	g := GuardStatus{Month: month, Limit: 1000, Used: 200, Updated: now.Unix()}
	b := fixtureBilling(now, 400)
	b.VMAtThrough = i64ptr(130)
	b.Reserve = i64ptr(50)
	for _, tc := range []struct{ remaining, pool, other, want int64 }{{400, 100, 50, 230}, {400, 990, 50, 10}, {math.MaxInt64, 100, 50, 750}, {50, 100, 1, 0}, {400, 100, 300, 0}} {
		b.Remaining = tc.remaining
		got, e := ceiling(b, g, tc.pool, tc.other, now)
		if e != nil || got != tc.want {
			t.Fatalf("ceiling=%d,%v want %d", got, e, tc.want)
		}
	}
}

func TestMonthlyGrantLifecycle(t *testing.T) {
	for _, n := range []int64{2, 123456, 12_000_000_001} {
		s, cfg, secrets, now := testStore(t)
		owner := session(t, s, "owner", now)
		base := user(t, s, "owner", now).Quota
		friend := user(t, s, "friend", now)
		now = now.Add(time.Second)
		must(t, s.Apply("generation-1", Snapshot{Online: map[string]int{owner: 1}, Traffic: map[string]Counter{owner: {Tx: base + 1}}}, now))
		healthyGuard(t, cfg, now, false)
		month, _ := billingTime(now)
		req := AdminRequest{MaxBytes: n, ExpectedMonth: month, Billing: fixtureBilling(now, n+friend.Remaining+500)}
		clock := func() time.Time { return now }
		ch := make(chan error, 2)
		for range 2 {
			go func() { _, err := s.grantOwner(req, "generation-1", clock); ch <- err }()
		}
		a, b := <-ch, <-ch
		if (a == nil) == (b == nil) {
			t.Fatalf("expected exactly one grant: %v %v", a, b)
		}
		must(t, s.Close())
		s, err := OpenStore(cfg, secrets, false, now)
		must(t, err)
		defer s.Close()
		v, err := s.View(now)
		must(t, err)
		if v.MonthlyGrant != n || v.QuotaPool != cfg.QuotaPoolBytes+n || user(t, s, "owner", now).Remaining != n-1 || user(t, s, "friend", now) != friend {
			t.Fatal("grant not isolated or not durable")
		}
		if err := s.ChangeUser("quota", "owner", "", base+10, now); err == nil {
			t.Fatal("changed base quota under grant")
		}
		sid := session(t, s, "owner", now)
		now = now.Add(time.Second)
		must(t, s.Apply("generation-1", Snapshot{Traffic: map[string]Counter{sid: {Rx: n - 1}}, Online: map[string]int{sid: 1}}, now))
		u := user(t, s, "owner", now)
		if !u.Exhausted || u.Pending == 0 {
			t.Fatal("effective quota did not queue ban")
		}
		if _, err = s.Authenticate(strings.Repeat("o", 32), "generation-1", now); !errors.Is(err, ErrDenied) {
			t.Fatal("authenticated through exhausted grant")
		}
		if _, e := s.grantOwner(req, "generation-1", clock); e == nil {
			t.Fatal("second grant after exhaustion")
		}
		local := now.In(billingLocation)
		next := time.Date(local.Year(), local.Month()+1, 1, 0, 0, 0, 0, billingLocation)
		for _, probe := range []time.Time{next.Add(-time.Nanosecond), next} {
			v, err = s.View(probe)
			must(t, err)
			if (v.MonthlyGrant > 0) != probe.Before(next) {
				t.Fatal("wrong LA expiry")
			}
		}
		if v.QuotaPool != cfg.QuotaPoolBytes || user(t, s, "owner", next).Quota != base || user(t, s, "owner", next).Remaining != base {
			t.Fatal("grant carried into next month")
		}
	}
}

func TestGrantRejectsWithoutMutation(t *testing.T) {
	s, cfg, _, now := testStore(t)
	clock := func() time.Time { return now }
	month, _ := billingTime(now)
	req := AdminRequest{MaxBytes: 100, ExpectedMonth: month, Billing: fixtureBilling(now, 1100)}
	healthyGuard(t, cfg, now, false)
	deny := func(r AdminRequest) {
		t.Helper()
		before, e := s.Meta()
		must(t, e)
		if _, e := s.grantOwner(r, "generation-1", clock); e == nil {
			t.Fatal("unsafe grant")
		}
		after, e := s.Meta()
		must(t, e)
		if before.Revision != after.Revision {
			t.Fatal("rejection persisted changes")
		}
	}
	deny(req)
	sid := session(t, s, "owner", now)
	now = now.Add(time.Second)
	must(t, s.Apply("generation-1", Snapshot{Online: map[string]int{sid: 1}, Traffic: map[string]Counter{sid: {Rx: 1000000}}}, now))
	for _, n := range []int64{-1, 0} {
		r := req
		r.MaxBytes = n
		deny(r)
	}
	r := req
	r.ExpectedMonth = "stale"
	deny(r)
	r = req
	r.Billing = nil
	deny(r)
	for _, change := range []func(*BillingEstimate){func(b *BillingEstimate) { b.Remaining = 1000 }, func(b *BillingEstimate) { b.AsOf = now.Unix() - 901 }, func(b *BillingEstimate) { b.AsOf = now.Unix() + 1 }, func(b *BillingEstimate) { b.Reserve = nil }, func(b *BillingEstimate) { b.Reserve = i64ptr(-1) }, func(b *BillingEstimate) { b.VMAtThrough = i64ptr(1) }} {
		b := *req.Billing
		change(&b)
		r.Billing = &b
		deny(r)
	}
	healthyGuard(t, cfg, now, true)
	deny(req)
	healthyGuard(t, cfg, now, false)
	g, e := ReadGuard(cfg.GuardStatusFile, now)
	must(t, e)
	g.Used = g.Limit - 1
	must(t, writeJSON(cfg.GuardStatusFile, g, 0644))
	deny(req)
	healthyGuard(t, cfg, now, false)
	must(t, os.WriteFile(cfg.HealthBlockedFile, []byte("blocked"), 0600))
	deny(req)
	must(t, os.Remove(cfg.HealthBlockedFile))
	base := s.cfg.QuotaPoolBytes
	s.cfg.QuotaPoolBytes = 180 * GiB
	deny(req)
	s.cfg.QuotaPoolBytes = base
	s.beforeCommit = func() error { return errors.New("injected rollback") }
	deny(req)
	s.beforeCommit = nil
	must(t, s.ChangeUser("disable", "owner", "", 0, now))
	deny(req)
	var present bool
	must(t, s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='monthly_owner_grants')`).Scan(&present))
	if present {
		t.Fatal("rejected grant created extension")
	}
}
