//go:build backends

package sqldb

import (
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storetest"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Докачку волны переподключений Since читает на каждого клиента разом
// (Linux-замеры шага 27): тело обязано копироваться не больше двух раз —
// буфер драйвера и строка декодированного сообщения. Срез database/sql под
// map до декодирования был третьей копией.
func TestSinceCopiesEachBodyAtMostTwice(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			st := newTestStore(t, driver, fresh(t), storetest.Options{})

			var ch channel.ID
			ch[0] = 0x27
			rcpt := []channel.Ref{{Private: ch}}
			body := `"` + strings.Repeat("x", 8190) + `"`
			drafts := make([]push.Draft, 100)
			for i := range drafts {
				drafts[i] = push.Draft{Message: &pb.OutgoingMessage{Body: body, Expiry: 3600}, Rcpt: rcpt}
			}
			_, err := st.Commit(t.Context(), "t", drafts)
			require.NoErrorf(t, err, "партия обязана фиксироваться")

			read := func() int {
				msgs, err := st.Since(t.Context(), "t", rcpt, protocol.MessageID{})
				require.NoErrorf(t, err, "Since обязан читать историю")
				return len(msgs)
			}
			require.Equalf(t, 100, read(), "докачка с начала истории — все сто сообщений")

			// Наименьшее из пяти чтений: выделения чужих горутин процесса (пулы,
			// циклы уборки соседних тестов) только добавляют, а не отнимают.
			perRead := 0.0
			for range 5 {
				var before, after runtime.MemStats
				runtime.GC()
				runtime.ReadMemStats(&before)
				read()
				runtime.ReadMemStats(&after)
				if d := float64(after.TotalAlloc - before.TotalAlloc); perRead == 0 || d < perRead {
					perRead = d
				}
			}

			payload := float64(100 * len(body))
			t.Logf("%s: Since ста тел — выделено %.0f КиБ на чтение, %.2f объёма тел", driver, perRead/1024, perRead/payload)
			// Под -race sync.Pool отбрасывает часть возвращённого, и пулы буферов
			// pgx выделяют заново ещё около 0,7 объёма тел: 2,9–3,1 против 4,1–4,2
			// без исправления (без -race — 2,3 против 3,4).
			limit := 2.5
			if raceDetector {
				limit = 3.5
			}
			assert.Lessf(t, perRead, limit*payload,
				"%s: Since ста тел по %d байт выделяет %.0f КиБ — %.1f объёма тел; больше двух копий тела быть не должно",
				driver, len(body), perRead/1024, perRead/payload)
		})
	}
}
