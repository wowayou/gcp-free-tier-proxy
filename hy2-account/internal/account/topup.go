package account

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Optional schema-2 extension, created only in the witnessed grant transaction.
const grantDDL = `CREATE TABLE IF NOT EXISTS monthly_owner_grants(month TEXT PRIMARY KEY, account_id TEXT NOT NULL REFERENCES accounts(id), bytes INTEGER NOT NULL CHECK(bytes>0), granted_at INTEGER NOT NULL, basis TEXT NOT NULL)`

type grantReader interface{ QueryRow(string, ...any) *sql.Row }
type monthGrant struct {
	id    string
	bytes int64
}

func readGrant(q grantReader, month string) (g monthGrant, err error) {
	var present bool
	if err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='monthly_owner_grants')`).Scan(&present); err != nil || !present {
		return
	}
	err = q.QueryRow(`SELECT account_id,bytes FROM monthly_owner_grants WHERE month=?`, month).Scan(&g.id, &g.bytes)
	if err == sql.ErrNoRows {
		err = nil
	}
	return
}
func (g monthGrant) forID(id string) int64 {
	if id == g.id {
		return g.bytes
	}
	return 0
}

// Root-reviewed, applicable billing-account/SKU estimate. Through is NOT the
// download time. Null/missing counter or reserve cannot mean a verified zero.
type BillingEstimate struct {
	Remaining   int64  `json:"remaining_free_bytes"`
	AsOf        int64  `json:"data_through_unix"`
	VMAtThrough *int64 `json:"vm_bytes_at_data_through"`
	Reserve     *int64 `json:"other_usage_and_uncertainty_reserve_bytes"`
}
type TopupCheck struct {
	Month          string           `json:"month"`
	OwnerRemaining *int64           `json:"owner_remaining_bytes"`
	GuardRemaining *int64           `json:"guard_remaining_bytes"`
	Granted        int64            `json:"already_granted_bytes"`
	Billing        *BillingEstimate `json:"operator_billing_estimate"`
	OtherReserved  int64            `json:"other_account_remaining_bytes"`
	MaxBytes       int64            `json:"grant_ceiling_bytes"`
	Reason         string           `json:"reason,omitempty"`
}

func ceiling(b *BillingEstimate, g GuardStatus, pool, other int64, now time.Time) (int64, error) {
	if b == nil {
		return 0, errors.New("applicable free balance unknown")
	}
	month, _ := billingTime(now)
	bm, _ := billingTime(time.Unix(b.AsOf, 0))
	if bm != month || g.Month != month || b.AsOf < now.Unix()-900 || b.AsOf > now.Unix() || g.Updated < b.AsOf || b.Remaining < 0 || b.VMAtThrough == nil || *b.VMAtThrough < 0 || *b.VMAtThrough > g.Used || b.Reserve == nil || *b.Reserve < 0 {
		return 0, errors.New("invalid, stale or unaligned billing evidence")
	}
	free := max(int64(0), b.Remaining-(g.Used-*b.VMAtThrough))
	free = max(int64(0), free-*b.Reserve)
	limit := min(free, g.Limit-g.Used) - other
	return max(int64(0), min(limit, g.Limit-pool)), nil
}
func checkTopup(v Status, b *BillingEstimate, now time.Time) TopupCheck {
	c := TopupCheck{Month: v.Month, Billing: b, Granted: v.MonthlyGrant}
	if v.GuardError == "" && v.Guard.Month == v.Month {
		c.GuardRemaining = &v.VMRemaining
	}
	var owner *UserView
	for i := range v.Users {
		u := &v.Users[i]
		if u.Name == "owner" {
			owner = u
			if v.DataError == "" {
				c.OwnerRemaining = &u.Remaining
			}
		} else if !u.Revoked {
			c.OtherReserved += u.Remaining
		}
	}
	switch {
	case !v.AuthAllowed || v.DataError != "" || v.StatsError != "" || v.CertificateError != "" || v.GuardError != "" || v.Guard.Month != v.Month:
		c.Reason = "health/guard not ready"
	case v.MonthlyGrant != 0:
		c.Reason = "month already granted"
	case owner == nil || owner.Disabled || owner.Revoked || !owner.Exhausted:
		c.Reason = "owner not eligible"
	case v.AllocatedQuota()-owner.Used > v.QuotaPool-owner.Quota:
		c.Reason = "other reservations exceed base pool"
	default:
		n, e := ceiling(b, v.Guard, v.QuotaPool, c.OtherReserved, now)
		if e != nil {
			c.Reason = e.Error()
		} else if n <= owner.Used-owner.Quota {
			c.Reason = "insufficient headroom"
		} else {
			c.MaxBytes = n
		}
	}
	return c
}
func (s *Store) grantOwner(req AdminRequest, gen string, clock func() time.Time) (int64, error) {
	var amount int64
	err := s.mutate(func(tx *sql.Tx, m Meta) error {
		now := clock()
		month, _ := billingTime(now)
		if req.ExpectedMonth != month || req.MaxBytes <= 0 {
			return errors.New("current billing month and positive confirmation cap required")
		}
		g, e := ReadGuard(s.cfg.GuardStatusFile, now)
		if e != nil || sharedBlocked(s.cfg.HealthBlockedFile) || !eFresh(m, now) || m.Hold || m.Generation != gen || s.pullUnresolved || !s.deltaBaselinedLocked(m.Generation) {
			return errors.New("guard or ledger not ready")
		}
		var id string
		var used, quota, other int64
		if err := tx.QueryRow(`SELECT a.id,a.quota,m.tx+m.rx+m.adjustment FROM accounts a JOIN months m ON m.account_id=a.id WHERE a.name='owner' AND NOT a.disabled AND NOT a.revoked AND m.month=?`, month).Scan(&id, &quota, &used); err != nil {
			return errors.New("eligible owner ledger unavailable")
		}
		allocated, e := allocatedPool(tx, month, id)
		if e != nil {
			return e
		}
		if allocated > s.cfg.QuotaPoolBytes-quota {
			return errors.New("other reservations exceed base pool")
		}
		if e = tx.QueryRow(`SELECT COALESCE(SUM(MAX(0,a.quota-COALESCE(m.tx+m.rx+m.adjustment,0))),0) FROM accounts a LEFT JOIN months m ON m.account_id=a.id AND m.month=? WHERE a.id<>? AND NOT a.revoked`, month, id).Scan(&other); e != nil {
			return e
		}
		limit, e := ceiling(req.Billing, g, s.cfg.QuotaPoolBytes, other, now)
		if e != nil {
			return e
		}
		amount = min(req.MaxBytes, limit)
		if used < quota || amount <= used-quota {
			return errors.New("no grantable headroom above existing usage")
		}
		basis := fmt.Sprintf("cap=%d free=%d through=%d vm_then=%d vm_now=%d reserve=%d other=%d", req.MaxBytes, req.Billing.Remaining, req.Billing.AsOf, *req.Billing.VMAtThrough, g.Used, *req.Billing.Reserve, other)
		if _, e = tx.Exec(grantDDL); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO monthly_owner_grants VALUES(?,?,?,?,?)`, month, id, amount, now.Unix(), basis); e != nil {
			return e
		}
		if _, e = tx.Exec(`UPDATE months SET exhausted=0 WHERE account_id=? AND month=?`, id, month); e != nil {
			return e
		}
		return audit(tx, now, "owner.topup", "owner", fmt.Sprintf("month=%s bytes=%d %s", month, amount, basis))
	})
	if err != nil {
		return 0, err
	}
	return amount, nil
}
