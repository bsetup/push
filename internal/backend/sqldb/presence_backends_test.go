//go:build backends

package sqldb

import (
	"testing"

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
