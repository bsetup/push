package tenant

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const probe = "sekret-probe-1917"

// Секреты не попадают в логи и тексты ошибок ни на одном уровне детализации
// (NFR-22). Ключ подписи — единственный секрет арендатора, и тип Secret
// обязан скрывать его во всех текстовых представлениях, какими бы путями
// значение ни попало в вывод: fmt с любым глаголом, slog в обоих форматах,
// сериализация в JSON.
func TestSecretIsRedactedInEveryTextForm(t *testing.T) {
	s := Secret(probe)

	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%d", "%x", "%X"} {
		assert.NotContainsf(t, fmt.Sprintf(verb, s), probe, "глагол %s не должен раскрывать секрет", verb)
	}
	assert.NotContainsf(t, fmt.Sprint(s), probe, "fmt.Sprint не должен раскрывать секрет")

	blob, err := json.Marshal(s)
	require.NoError(t, err)
	assert.NotContainsf(t, string(blob), probe, "json.Marshal не должен раскрывать секрет")
}

// Структура арендатора целиком — частый гость отладочного вывода; ключ не
// должен утекать и через неё.
func TestTenantStructDoesNotLeakKey(t *testing.T) {
	tn := Tenant{ID: "portal", Key: Secret(probe)}

	for _, verb := range []string{"%v", "%+v", "%#v"} {
		assert.NotContainsf(t, fmt.Sprintf(verb, tn), probe, "печать структуры глаголом %s не должна раскрывать ключ", verb)
	}
}

// slog — штатный путь всего вывода процесса (text в dev, JSON в проде);
// секрет обязан быть скрыт в обоих хендлерах.
func TestSecretIsRedactedInSlog(t *testing.T) {
	for name, handler := range map[string]func(*bytes.Buffer) slog.Handler{
		"text": func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) },
		"json": func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			slog.New(handler(&buf)).Info("тест", slog.Any("key", Secret(probe)), slog.Any("tenant", Tenant{Key: Secret(probe)}))
			assert.NotContainsf(t, buf.String(), probe, "хендлер %s не должен раскрывать секрет", name)
		})
	}
}

// Скрытие — только для текстовых представлений: проверке подписи нужны
// настоящие байты, и они обязаны оставаться доступными явным методом.
func TestSecretBytesAndEmptiness(t *testing.T) {
	assert.Equalf(t, []byte(probe), Secret(probe).Bytes(), "Bytes отдаёт ключ как есть")
	assert.Truef(t, Secret("").Empty(), "пустой секрет распознаётся")
	assert.Falsef(t, Secret(probe).Empty(), "непустой секрет не считается пустым")
}
