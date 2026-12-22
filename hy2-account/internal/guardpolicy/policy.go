// Package guardpolicy verifies observed thresholds against operator approval,
// independently of the writable live guard status. It never executes shell data.
package guardpolicy

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	GiB           int64 = 1 << 30
	LegacyWarn          = 150 * GiB
	LegacyLimit         = 180 * GiB
	StaleSeconds        = 180
	FutureSeconds       = 5
)

// Matches requires an exact canonical pair, not merely a higher ceiling.
// A configured but missing, writable or malformed policy never falls back.
func Matches(path string, warn, limit int64) bool {
	if path == "" {
		return warn == LegacyWarn && limit == LegacyLimit
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || warn < 0 || warn >= limit || limit%GiB != 0 || warn%GiB != 0 || limit/GiB > 999999 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 {
		return false
	}
	expected := fmt.Sprintf("WARN_GIB=%d\nLIMIT_GIB=%d\n", warn/GiB, limit/GiB)
	b, err := io.ReadAll(io.LimitReader(f, int64(len(expected)+1)))
	return err == nil && string(b) == expected
}
