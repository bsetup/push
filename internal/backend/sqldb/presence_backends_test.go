//go:build backends

package sqldb

import (
	"testing"
	"time"

	"bsetup-push/internal/backend/presencetest"
	"bsetup-push/internal/push"
)

func TestPresenceSatisfiesPortContract(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			presencetest.Run(t, func(t *testing.T, o presencetest.Options) push.Presence {
				return newTestPresence(t, fresh(t), o)
			})
		})
	}
}

func TestProcessCleanupKeepsRepublishedAcrossDialects(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			base := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)
			clock := &fixedClock{at: base}
			p := newTestPresence(t, fresh(t), presencetest.Options{
				Now:         clock.Now,
				OnlineTTL:   100 * time.Second,
				OnlineDelta: 30 * time.Second,
			})
			assertProcessCleanupKeepsRepublished(t, p, base, clock)
		})
	}
}
