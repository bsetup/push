package transport

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Кадр окна коалесцирования — склейка кадров сообщений, пришедших за окно
// (FR-17, ADR-0043), и собирается она одним выделением точного размера. Рост
// среза по куску у больших кадров перевыделял его почти на каждом куске: окно
// из восьми кадров по 128 КиБ стоило больше четырёх размеров кадра на одно
// соединение (СК-203). Внутри замера — только отдача окна: кодирование кадров
// сообщений (раз на сообщение, П7-02) и склейка; публикации — до него.
func TestWebSocketWindowFrameIsJoinedOnce(t *testing.T) {
	const (
		messages = 8
		size     = 128 << 10
	)
	h := newWSHarness(t, func(o *tuning) { o.BufferBytes = 16 << 20 })
	c := h.mustDial(t, wsTarget(t, chanPrivate, "binaryMode=true"))
	c.SetReadLimit(4 << 20)
	h.awaitSubscribed(t, 1)

	// Первое сообщение уходит сразу и открывает окно в 400 мс: всё, что
	// опубликовано за окно, копится и уходит одним кадром по его истечении.
	h.publish(t, chanPrivate, `"окно"`, 3600)
	require.Lenf(t, wsBatch(t, c).GetResponses(), 1, "первое сообщение уходит сразу, отдельным кадром")
	body := `"` + strings.Repeat("x", size) + `"`
	for range messages {
		h.publish(t, chanPrivate, body, 3600)
	}

	var frame int64
	spent := allocated(func() {
		ctx, cancel := context.WithTimeout(t.Context(), wsWait)
		defer cancel()
		typ, r, err := c.Reader(ctx)
		require.NoErrorf(t, err, "кадр окна обязан прийти")
		require.Equalf(t, websocket.MessageBinary, typ, "в binaryMode кадр бинарный")
		frame, err = io.Copy(io.Discard, r)
		require.NoErrorf(t, err, "кадр окна читается")
	})

	require.Greaterf(t, frame, int64(messages*size),
		"все %d сообщений обязаны прийти одним кадром окна: кадр %d байт", messages, frame)
	assert.Lessf(t, spent, uint64(3*frame),
		"отдача окна в %d КиБ выделила %d КиБ: кодирование кадров сообщений и одна склейка — около двух размеров кадра",
		frame>>10, spent>>10)
}
