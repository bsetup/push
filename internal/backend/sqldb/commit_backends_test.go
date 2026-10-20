//go:build backends

package sqldb

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storestress"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Отказ партии после того, как её строки уже легли в транзакцию, не оставляет
// ни строки, ни mid: тела, реестр и ссылки пишутся той же транзакцией, что
// приращает счётчик (ADR-0040). Контрактный набор обрывает партию на
// кодировании тела, раньше первой вставки; здесь обрыв — между вставками.
func TestCommitFailedBetweenStatementsLeavesNothing(t *testing.T) {
	for driver, fresh := range liveDialects() {
		for _, stage := range []string{"тела", "реестр"} {
			t.Run(driver+"/"+stage, func(t *testing.T) {
				st := openStress(t, driver, fresh(t), nil)
				ref := storestress.RandomRef(t)
				first, err := storestress.Publish(t.Context(), st, "portal", "до", 3600, ref)
				require.NoErrorf(t, err, "первая публикация обязана проходить")

				broken := errors.New("обрыв посреди партии")
				st.commitFault = func(at string) error {
					if at == stage {
						return broken
					}
					return nil
				}
				_, err = st.Commit(t.Context(), "portal", []push.Draft{
					{Message: &pb.OutgoingMessage{Body: "a", Expiry: 3600}, Rcpt: []channel.Ref{ref}},
					{Message: &pb.OutgoingMessage{Body: "b", Expiry: 3600}, Rcpt: []channel.Ref{ref}},
				})
				require.ErrorIsf(t, err, broken, "обрыв обязан дойти до вызывающего")
				assert.Falsef(t, errors.Is(err, push.ErrUncertain), "обрыв до фиксации — определённый отказ: %v", err)
				st.commitFault = nil

				got, err := st.Since(t.Context(), "portal", []channel.Ref{ref}, first)
				require.NoErrorf(t, err, "история обязана читаться")
				assert.Emptyf(t, got, "после обрыва на стадии %q в истории не остаётся ни строки партии", stage)
				var bodies int
				require.NoError(t, st.db.QueryRowContext(t.Context(), "SELECT count(*) FROM messages").Scan(&bodies))
				assert.Equalf(t, 1, bodies, "тела оборванной партии откатываются вместе с ней")

				next, err := storestress.Publish(t.Context(), st, "portal", "после", 3600, ref)
				require.NoErrorf(t, err, "публикация после обрыва обязана проходить")
				assert.Equalf(t, first.Counter()+1, next.Counter(),
					"оборванная партия не расходует mid: после %s выдано %s", first, next)
			})
		}
	}
}
