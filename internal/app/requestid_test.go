package app

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Вне запроса — фоновые задачи, старт процесса — Logger обязан отдавать
// slog.Default(), а не nil и не пустышку: вызывающий код не проверяет контекст.
func TestLoggerFallsBackToDefaultOutsideRequest(t *testing.T) {
	got := Logger(context.Background())

	assert.Samef(t, slog.Default(), got, "без логгера в контексте обязан возвращаться slog.Default()")
}

// request_id живёт в логгере, а не повторяется в каждом LogAttrs (NFR-15):
// одна функция кладёт логгер с атрибутом в контекст, парная достаёт — и
// каждая запись через него несёт идентификатор запроса.
func TestWithRequestIDStampsEveryRecord(t *testing.T) {
	var buf bytes.Buffer
	base := slog.New(slog.NewJSONHandler(&buf, nil))

	ctx := WithRequestID(context.Background(), base, "req-42")
	Logger(ctx).Info("первая")
	Logger(ctx).Warn("вторая", "k", "v")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Lenf(t, lines, 2, "две записи обязаны дать две строки, вывод: %q", buf.String())
	for i, line := range lines {
		var rec map[string]any
		require.NoErrorf(t, json.Unmarshal([]byte(line), &rec), "строка %d обязана быть JSON: %q", i, line)
		assert.Equalf(t, "req-42", rec["request_id"], "запись %d обязана нести request_id: %q", i, line)
	}
}
