//go:build backends

package sqldb

import (
	"testing"
	"time"

	"bsetup-push/internal/backend/presencetest"
	"bsetup-push/internal/push"
)

// Драйвер проходит общий контрактный набор порта Presence (NFR-10) на живых
// MySQL и PostgreSQL. Каждый вызов фабрики получает пустую базу или схему:
// чужие строки в таблице сделали бы протухание метки и вычистку мёртвой записи
// процесса зависящими от соседнего теста.
func TestPresenceSatisfiesPortContract(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			presencetest.Run(t, func(t *testing.T, o presencetest.Options) push.Presence {
				return newTestPresence(t, fresh(t), o)
			})
		})
	}
}

// Та же детерминированная гонка выборки и переиздания (FR-40) — на живых
// MySQL и PostgreSQL: переизданная запись остаётся, а замолчавший сосед уходит
// из presence_processes физически. Сценарий общий с тестом на файле SQLite,
// чтобы обе СУБД проверяли одно и то же поведение.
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
