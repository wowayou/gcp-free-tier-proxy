package main

import (
	"os"
	"strings"
	"testing"
)

func TestTopupRequiresReviewedInputAndExactReceipt(t *testing.T) {
	cfg, calls := fakeAdmin(t)
	proof := privateFile(t, `{"remaining_free_bytes":98765,"data_through_unix":123,"vm_bytes_at_data_through":0,"other_usage_and_uncertainty_reserve_bytes":17}`)
	args := []string{"topup", "grant", "--max-bytes", "12345", "--expected-month", "2026-11", "--billing-file", proof}
	for _, bad := range [][]string{args[:2], args[:4], args[:6], append(append([]string{}, args...), "--accept-possible-cost"), {"topup", "check", "--max-bytes", "12345"}} {
		if admin(cfg, bad) == nil {
			t.Fatal("invalid grant/check accepted")
		}
	}
	if err := os.Chmod(proof, 0644); err != nil {
		t.Fatal(err)
	}
	if admin(cfg, args) == nil {
		t.Fatal("unsafe evidence mode")
	}
	if len(calls) != 0 {
		t.Fatal("invalid grant reached socket")
	}
	if err := os.Chmod(proof, 0600); err != nil {
		t.Fatal(err)
	}
	err := admin(cfg, args)
	if err == nil || !strings.Contains(err.Error(), "receipt invalid") {
		t.Fatal("missing receipt must not report success", err)
	}
	req := <-calls
	if req.Action != "topup-grant" || req.MaxBytes != 12345 || req.ExpectedMonth != "2026-11" || req.Billing == nil || req.Billing.Reserve == nil || *req.Billing.Reserve != 17 {
		t.Fatal("CLI changed grant contract")
	}
}
