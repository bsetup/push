package sqlite

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Докачку волны переподключений Since читает на каждого клиента разом:
// десять тысяч переподключений по сотне сообщений — гигабайт тел за
// секунду (Linux-замеры шага 27). Тело обязано копироваться не больше двух
// раз — буфер драйвера и строка декодированного сообщения: третья копия,
// срез database/sql под map до декодирования, утраивала память чтения.
func TestSinceCopiesEachBodyAtMostTwice(t *testing.T) {
	st, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "store.db"), Options{OpTimeout: 30 * time.Second})
	require.NoErrorf(t, err, "хранилище sqlite обязано открываться на временном файле")
	t.Cleanup(func() { require.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })

	var ch channel.ID
	ch[0] = 0x27
	rcpt := []channel.Ref{{Private: ch}}
	body := `"` + strings.Repeat("x", 8190) + `"`
	drafts := make([]push.Draft, 100)
	for i := range drafts {
		drafts[i] = push.Draft{Message: &pb.OutgoingMessage{Body: body, Expiry: 3600}, Rcpt: rcpt}
	}
	_, err = st.Commit(t.Context(), "t", drafts)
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
	t.Logf("Since ста тел: выделено %.0f КиБ на чтение — %.2f объёма тел", perRead/1024, perRead/payload)
	assert.Lessf(t, perRead, 2.5*payload,
		"Since ста тел по %d байт выделяет %.0f КиБ — %.1f объёма тел; больше двух копий тела быть не должно",
		len(body), perRead/1024, perRead/payload)
}
