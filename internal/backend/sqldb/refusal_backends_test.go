//go:build backends

package sqldb

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/presencetest"
	"bsetup-push/internal/backend/storetest"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

// Отказ чтения хранилища и присутствия называет арендатора, а не канал: ядро
// пишет такие отказы в журнал на уровне error, а знание идентификатора
// приватного канала равно праву читать канал (channel/parse.go; СК-29).
// Отказ здесь — отменённый контекст: он доходит до запроса по первому же ключу
// подписки.
func TestReadRefusalsDoNotNameChannel(t *testing.T) {
	private := mustChannelID(t, "aa0000000000000000000000000000a1")
	public := mustChannelID(t, "bb0000000000000000000000000000b2")
	subscriptions := map[string][]channel.Ref{
		"приватная и публичная части": {{Private: private, Public: public, HasPublic: true}},
		"только публичная часть":      {{Public: public, HasPublic: true}},
	}
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			dsn := fresh(t)
			st := newTestStore(t, driver, dsn, storetest.Options{})
			pr := newTestPresence(t, dsn, presencetest.Options{})
			canceled, cancel := context.WithCancel(t.Context())
			cancel()

			for name, rcpt := range subscriptions {
				_, sinceErr := st.Since(canceled, "portal", rcpt, protocol.MessageID{})
				_, lastErr := st.LastID(canceled, "portal", rcpt)
				touchErr := pr.Touch(canceled, "portal", rcpt)
				_, onlineErr := pr.Online(canceled, "portal", rcpt)

				for op, err := range map[string]error{
					"Since": sinceErr, "LastID": lastErr, "Touch": touchErr, "Online": onlineErr,
				} {
					require.Errorf(t, err, "%s, %s: отменённый контекст обязан давать отказ", name, op)
					require.ErrorIsf(t, err, context.Canceled, "%s, %s: причина отказа сохраняется: %v", name, op, err)
					assert.Containsf(t, err.Error(), `"portal"`, "%s, %s: отказ называет арендатора: %v", name, op, err)
					for _, id := range []channel.ID{private, public} {
						assert.NotContainsf(t, err.Error(), id.Hex(),
							"%s, %s: отказ не называет идентификатор канала: %v", name, op, err)
					}
				}
			}
		})
	}
}
