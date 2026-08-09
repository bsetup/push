//go:build backends

package sqldb

import (
	"testing"

	"bsetup-push/internal/backend/presencetest"
	"bsetup-push/internal/push"
)

// Тот же контрактный набор порта Presence на живых MySQL и PostgreSQL (NFR-10).
// Каждый вызов фабрики получает пустое пространство данных: контракт проверяет
// и протухание метки, и вычистку мёртвой записи процесса, а чужие строки в
// таблице сделали бы результат зависящим от соседнего теста.
func TestPresenceSatisfiesPortContract(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			presencetest.Run(t, func(t *testing.T, o presencetest.Options) push.Presence {
				return newTestPresence(t, fresh(t), o)
			})
		})
	}
}
