package sqlite

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

const (
	testTenant  = "portal-a"
	testChannel = "aa000000000000000000000000000001"
)

var testClock = time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)

func fixedOptions() Options {
	return Options{Now: func() time.Time { return testClock }}
}

// Отличие от драйвера в памяти, ради которого sqlite и существует: и история,
// и счётчик арендатора переживают перезапуск процесса. Счётчик, начавшийся бы
// заново, выдал бы mid меньше уже выданных клиентам курсоров — ровно поломка
// оригинала, от которой избавляет ADR-0002.
func TestStoreKeepsHistoryAndCounterAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	ref := channel.Ref{Private: mustChannelID(t, testChannel)}

	before, err := NewStore(t.Context(), path, fixedOptions())
	require.NoErrorf(t, err, "первое открытие базы обязано пройти")
	id, err := before.NextID(t.Context(), testTenant)
	require.NoError(t, err)
	require.NoError(t, before.Append(t.Context(), testTenant, message(id, "до перезапуска"), []channel.Ref{ref}))
	require.NoErrorf(t, before.Close(), "закрытие базы обязано пройти")

	after, err := NewStore(t.Context(), path, fixedOptions())
	require.NoErrorf(t, err, "повторное открытие существующей базы обязано пройти — схема идемпотентна")
	t.Cleanup(func() { require.NoError(t, after.Close()) })

	next, err := after.NextID(t.Context(), testTenant)
	require.NoError(t, err)
	assert.Equalf(t, uint64(2), next.Counter(),
		"счётчик обязан продолжиться после перезапуска, а не начаться заново: выдано %s", next)

	got, err := after.Since(t.Context(), testTenant, []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)
	require.Lenf(t, got, 1, "история обязана пережить перезапуск процесса")
	assert.Equalf(t, "до перезапуска", got[0].GetBody(), "тело сообщения обязано вернуться дословно")
}

// Открытый вопрос, оставленный шагом 3 и закрываемый здесь: счётчик арендатора
// упёрся в 16 цифр. Испорченный mid сломал бы докачку у всех клиентов
// арендатора разом, поэтому NextID отказывает явно и называет вышедшее за
// разряд значение (NFR-13). Дойти до предела вызовами нельзя — до него 10¹⁶
// публикаций, поэтому счётчик выставляется прямо в таблице.
func TestNextIDRefusesExhaustedTenantCounter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	st, err := NewStore(t.Context(), path, fixedOptions())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })

	db, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO counters (tenant, last_sec, counter) VALUES (?, ?, ?)`,
		testTenant, testClock.Unix(), 9999999999999998)
	require.NoErrorf(t, err, "подготовка счётчика у предела обязана пройти")

	last, err := st.NextID(t.Context(), testTenant)
	require.NoErrorf(t, err, "последнее представимое значение счётчика обязано выдаваться")
	assert.Equalf(t, uint64(9999999999999999), last.Counter(), "предельное значение счётчика — шестнадцать девяток")

	_, err = st.NextID(t.Context(), testTenant)
	require.Errorf(t, err, "за пределом шестнадцати цифр обязан быть явный отказ, а не испорченный mid")
	assert.ErrorContainsf(t, err, "10000000000000000",
		"отказ обязан называть вышедшее за разряд значение, иначе причину не найти: %v", err)
	assert.ErrorContainsf(t, err, testTenant, "отказ обязан называть арендатора: %v", err)
}

// Каталог базы создаётся при открытии: в пресете standalone база заводится при
// первом запуске, и отказ «нет такого каталога» был бы единственным
// препятствием к работе из коробки.
func TestOpenCreatesDirectoryForDatabaseFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "var", "lib", "store.db")

	st, err := NewStore(t.Context(), path, fixedOptions())
	require.NoErrorf(t, err, "открытие базы в несуществующем каталоге обязано создать каталог")
	t.Cleanup(func() { require.NoError(t, st.Close()) })

	assert.FileExistsf(t, path, "файл базы обязан появиться по указанному пути")
}

// Пустая строка подключения — отказ при открытии, а не база во временном
// файле неизвестно где: «явный отказ вместо неработающей конфигурации».
func TestOpenRejectsEmptyDSN(t *testing.T) {
	_, err := Open(t.Context(), "   ")
	require.Errorf(t, err, "без пути к файлу драйверу нечего открывать")
	assert.ErrorContainsf(t, err, "путь к файлу", "отказ обязан объяснять, чего не хватает: %v", err)
}

// Параметры соединения, без которых драйвер работает неверно под нагрузкой,
// проставляются сами, но заданные оператором не переопределяются.
func TestWithDefaultsKeepsOperatorParameters(t *testing.T) {
	params, err := withDefaults("")
	require.NoError(t, err)
	for _, want := range []string{"busy_timeout%285000%29", "journal_mode%28WAL%29", "_txlock=immediate"} {
		assert.Containsf(t, params, want, "умолчание %q обязано попасть в строку подключения: %s", want, params)
	}

	params, err = withDefaults("_pragma=journal_mode(DELETE)&_txlock=exclusive")
	require.NoError(t, err)
	assert.Containsf(t, params, "journal_mode%28DELETE%29", "выбор оператора обязан остаться: %s", params)
	assert.NotContainsf(t, params, "journal_mode%28WAL%29", "умолчание не должно дублировать заданное: %s", params)
	assert.Containsf(t, params, "_txlock=exclusive", "выбор оператора обязан остаться: %s", params)
}

func mustChannelID(t *testing.T, hexID string) channel.ID {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoError(t, err)
	return id
}

func message(id protocol.MessageID, body string) *pb.OutgoingMessage {
	return &pb.OutgoingMessage{
		Id:      id.Bytes(),
		Body:    body,
		Expiry:  3600,
		Created: uint32(id.Created().Unix()), //nolint:gosec // старшие 10 цифр mid — секунды, в uint32 они помещаются до 2106 года
	}
}
