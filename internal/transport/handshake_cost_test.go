package transport

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// largeSubprotocols — Sec-WebSocket-Protocol не короче size байт из
// различных коротких токенов: повтор ws отвергает, различные проходят
// грамматику, а короткие дают больше всего записей в карте повторов на байт.
func largeSubprotocols(size int) string {
	var b strings.Builder
	b.Grow(size + 16)
	for i := 0; b.Len() < size; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatInt(int64(i), 36))
	}
	return b.String()
}

// Сторож рукопожатия разбирает Sec-WebSocket-Protocol до проверки подписи — в
// карту повторов, по памяти кратную числу токенов, а длину заголовка держит
// только max_header_bytes. Разбор — один на апгрейд: обработчик берёт
// подпротокол у сторожа, а библиотеке достаётся заголовок из одного токена
// (СК-204). До правки заголовок разбирали сторож, обработчик и сама
// библиотека. Цена разбора — выделения одного вызова firstSubprotocol на том
// же заголовке; апгрейд обязан стоить меньше полутора таких.
func TestWebSocketParsesSubprotocolsOnce(t *testing.T) {
	h := newWSHarness(t)
	protocols := largeSubprotocols(queryCostSize)
	target := wsTarget(t, chanPrivate)
	probe := get(t, target)
	probe.Header.Set(headerWSProtocol, protocols)
	one := allocated(func() { _, _ = firstSubprotocol(probe) })
	handshake := handshakeWith(target, "Sec-WebSocket-Version: 13", headerWSProtocol+": "+protocols)

	spent := allocated(func() {
		conn, err := net.Dial("tcp", h.srv.Listener.Addr().String())
		require.NoErrorf(t, err, "подключение к слушателю")
		require.NoErrorf(t, conn.SetDeadline(time.Now().Add(dialWait)), "срок соединения ставится")
		_, err = io.WriteString(conn, handshake)
		require.NoErrorf(t, err, "рукопожатие уходит")
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoErrorf(t, err, "ответ на рукопожатие читается")
		require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд с различными подпротоколами принят")
		assert.Equalf(t, "0", resp.Header.Get(headerWSProtocol), "ответ называет первый предложенный подпротокол")
		h.awaitSubscribed(t, 1)
		require.NoError(t, conn.Close())
		require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() == 0 }, wsWait, time.Millisecond,
			"закрытое клиентом соединение обязано сняться с реестра")
	})

	assert.Lessf(
		t,
		spent,
		one*3/2,
		"апгрейд с Sec-WebSocket-Protocol в %d КиБ выделил %d КиБ при %d КиБ на один разбор: заголовок разбирается больше одного раза",
		queryCostSize>>10,
		spent>>10,
		one>>10,
	)
}
