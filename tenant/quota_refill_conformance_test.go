package tenant

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestQuotaRegistryFractionalRefill(t *testing.T) {
	const id = "refill"
	type bucket struct {
		name  string
		check func(string) error
	}
	for _, tc := range []struct {
		name        string
		apiTarget   bool
		midpoint    string
		peerCredits int
	}{
		{"workflow-idle", false, "idle", 2},
		{"workflow-target-denied", false, "target-denied", 2},
		{"workflow-peer-spent", false, "peer-spent", 1},
		{"api-idle", true, "idle", 2},
		{"api-target-denied", true, "target-denied", 2},
		{"api-peer-spent", true, "peer-spent", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reg := NewQuotaRegistry()
				q := DefaultQuota(id)
				target := bucket{"workflow", reg.CheckWorkflowRate}
				peer := bucket{"API", reg.CheckAPIRate}
				if tc.apiTarget {
					target, peer = peer, target
					q.MaxWorkflowsPerMinute, q.MaxAPIRequestsPerMinute = 2, 1
				} else {
					q.MaxWorkflowsPerMinute, q.MaxAPIRequestsPerMinute = 1, 2
				}
				reg.SetQuota(q)
				start := time.Now()

				// Check the immediate refusal even when a credit was missing.
				// At the midpoint, zero means check only for refusal.
				spend := func(b bucket, credits int) {
					t.Helper()
					for i := range credits {
						if err := b.check(id); err != nil {
							t.Errorf("+%s %s credit %d/%d: %v", time.Since(start), b.name, i+1, credits, err)
						}
					}
					if err := b.check(id); err == nil || !strings.Contains(err.Error(), b.name+" rate limit") {
						t.Errorf("+%s want immediate %s rate refusal after %d credits, got %v", time.Since(start), b.name, credits, err)
					}
				}

				spend(target, 1)
				spend(peer, 2)
				synctest.Sleep(30 * time.Second)
				switch tc.midpoint {
				case "idle":
				case "target-denied":
					spend(target, 0)
				case "peer-spent":
					spend(peer, 1)
				default:
					t.Errorf("unknown midpoint %q", tc.midpoint)
				}
				synctest.Sleep(30 * time.Second)
				spend(target, 1)
				spend(peer, tc.peerCredits)

				usage, ok := reg.GetUsageSnapshot(id)
				if !ok || usage.WorkflowTokens != 0 || usage.APITokens != 0 || usage.ConcurrentWorkflows != 0 {
					t.Errorf("expected exhausted buckets and no workflow slots in use, got %+v (ok=%t)", usage, ok)
				}
			})
		})
	}
}
