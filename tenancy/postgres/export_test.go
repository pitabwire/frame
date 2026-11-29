package postgres

import (
	"sync/atomic"
	"testing"
)

// CountPolicyRenders counts the wanted-policy probe renders until the test
// ends.
func CountPolicyRenders(t testing.TB) *atomic.Int64 {
	t.Helper()
	var n atomic.Int64
	policyRendered = func() { n.Add(1) }
	t.Cleanup(func() { policyRendered = nil })
	return &n
}
