package logrepeat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// journal — журнал случая: записи в JSON по одной на строку.
type journal struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (j *journal) Write(p []byte) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.buf.Write(p)
}

func (j *journal) logger(level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(j, &slog.HandlerOptions{Level: level}))
}

func (j *journal) records(t *testing.T) []map[string]any {
	t.Helper()
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(j.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		require.NoErrorf(t, json.Unmarshal([]byte(line), &rec), "строка журнала обязана быть JSON: %q", line)
		out = append(out, rec)
	}
	return out
}

// clock — часы случая, переводимые вручную.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newClock() *clock { return &clock{now: time.Date(2026, time.October, 20, 12, 0, 0, 0, time.UTC)} }

// Повторяющийся отказ оставляет в журнале одну запись на окно, а не по записи
// на событие: долгий отказ хранилища или сканер, перебирающий пути, иначе
// заливали бы журнал, и редкая чужая запись в нём терялась бы (NFR-14).
func TestRepeatsInsideWindowAreSuppressed(t *testing.T) {
	var j journal
	c := newClock()
	r := New(time.Minute, c.Now)
	log := j.logger(slog.LevelInfo)

	for i := range 50 {
		r.Log(t.Context(), log, slog.LevelError, "store", "отказ", slog.Int("n", i))
	}

	got := j.records(t)
	require.Lenf(t, got, 1, "пятьдесят отказов одного ключа в окне обязаны дать одну запись, журнал: %v", got)
	assert.EqualValuesf(t, 0, got[0]["n"], "проходит первая запись окна, а не случайная")
	assert.NotContainsf(t, got[0], "suppressed", "первой записи окна нечего сообщать о подавленных: %v", got[0])
}

// Первая запись следующего окна называет число подавленных: по журналу видно,
// что отказ продолжался, и насколько часто, — само событие считает метрика.
func TestFirstRecordAfterWindowCarriesSuppressedCount(t *testing.T) {
	var j journal
	c := newClock()
	r := New(time.Minute, c.Now)
	log := j.logger(slog.LevelInfo)

	for range 7 {
		r.Log(t.Context(), log, slog.LevelWarn, "v5", "отклонён")
	}
	c.advance(time.Minute)
	r.Log(t.Context(), log, slog.LevelWarn, "v5", "отклонён")
	r.Log(t.Context(), log, slog.LevelWarn, "v5", "отклонён")

	got := j.records(t)
	require.Lenf(t, got, 2, "окно и следующее за ним — две записи, журнал: %v", got)
	assert.EqualValuesf(t, 6, got[1]["suppressed"],
		"первая запись нового окна обязана назвать шесть подавленных повторов прошлого, получено %v", got[1])
}

// Ключи прореживаются независимо: отказ хранилища одного арендатора не
// заглушает отказ другого и тем более запись о другом отказе.
func TestKeysAreIndependent(t *testing.T) {
	var j journal
	r := New(time.Minute, newClock().Now)
	log := j.logger(slog.LevelInfo)

	for _, key := range []string{"lose/a", "lose/b", "target", "lose/a", "target"} {
		r.Log(t.Context(), log, slog.LevelError, key, "отказ "+key)
	}

	got := j.records(t)
	msgs := make([]string, 0, len(got))
	for _, rec := range got {
		msgs = append(msgs, fmt.Sprint(rec["msg"]))
	}
	assert.Equalf(t, []string{"отказ lose/a", "отказ lose/b", "отказ target"}, msgs,
		"каждый ключ обязан пройти первой записью своего окна")
}

// Отключённый уровень не считается вовсе: подавленными называются только
// записи, которые иначе попали бы в журнал.
func TestDisabledLevelIsNotCounted(t *testing.T) {
	var j journal
	c := newClock()
	r := New(time.Minute, c.Now)
	log := j.logger(slog.LevelWarn)

	r.Log(t.Context(), log, slog.LevelDebug, "k", "отладка")
	r.Log(t.Context(), log, slog.LevelWarn, "k", "предупреждение")

	got := j.records(t)
	require.Lenf(t, got, 1, "отладочная запись при уровне warn не пишется и окна не открывает, журнал: %v", got)
	assert.Equalf(t, "предупреждение", got[0]["msg"], "первая видимая запись ключа обязана пройти")
	assert.NotContainsf(t, got[0], "suppressed", "отключённый уровень подавленным не считается: %v", got[0])
}

// Нулевой прореживатель не прореживает: компонент, собранный без него,
// пишет каждую запись, а не теряет их.
func TestNilRepeatsLogsEverything(t *testing.T) {
	var j journal
	var r *Repeats
	log := j.logger(slog.LevelInfo)

	for range 3 {
		r.Log(context.Background(), log, slog.LevelError, "k", "отказ")
	}
	assert.Lenf(t, j.records(t), 3, "без прореживателя каждая запись обязана дойти до журнала")
}

// Число ключей ограничено: ключи сверх предела делят одну общую корзину
// «прочие» и прореживаются вместе, а память не растёт с каждым новым ключом.
// На коде до круга исправлений 1 ключ сверх предела писался каждый раз — поток
// новых ключей на заполненной таблице шёл в журнал без прореживания.
func TestKeyCountIsBounded(t *testing.T) {
	var j journal
	c := newClock()
	r := New(time.Minute, c.Now)
	log := j.logger(slog.LevelInfo)

	for i := range maxKeys + 100 {
		r.Log(t.Context(), log, slog.LevelWarn, fmt.Sprintf("k%d", i), "отказ")
	}
	assert.LessOrEqualf(t, r.size(), maxKeys, "ключей не больше %d", maxKeys)
	assert.Lenf(t, j.records(t), maxKeys+1,
		"каждый заведённый ключ проходит первой записью, а сто ключей сверх предела — одной на всех")

	// Окна старых ключей закончились — их место освобождается под новые.
	c.advance(2 * time.Minute)
	r.Log(t.Context(), log, slog.LevelWarn, "свежий", "отказ")
	r.Log(t.Context(), log, slog.LevelWarn, "свежий", "отказ")
	assert.Lenf(t, j.records(t), maxKeys+2,
		"после уборки отживших окон новый ключ заводится своим: второй его повтор подавлен")
}

// Уборка заполненной таблицы — не чаще раза в окно: раньше окна ни один ключ,
// заведённый после прошлой уборки, не истечёт, и проход по тысяче ключей на
// каждый новый ключ был бы ценой без пользы — тот же шаблон, что П4-09 у
// ограничителя частоты. Тест считает проходы уборки, а не время. На коде до
// круга исправлений 1 каждый новый ключ при заполненной таблице платил полный
// проход.
func TestFullTableSweepsAtMostOncePerWindow(t *testing.T) {
	var j journal
	c := newClock()
	r := New(time.Minute, c.Now)
	log := j.logger(slog.LevelInfo)

	for i := range maxKeys {
		r.Log(t.Context(), log, slog.LevelWarn, fmt.Sprintf("живой%d", i), "отказ")
	}
	const burst = 10000
	for i := range burst {
		r.Log(t.Context(), log, slog.LevelWarn, fmt.Sprintf("новый%d", i), "отказ")
	}
	assert.LessOrEqualf(t, r.passes(), 1, "%d новых ключей при заполненной таблице — не больше одной уборки, вышло %d",
		burst, r.passes())

	c.advance(30 * time.Second)
	for i := range burst {
		r.Log(t.Context(), log, slog.LevelWarn, fmt.Sprintf("ещё%d", i), "отказ")
	}
	assert.LessOrEqualf(t, r.passes(), 1, "внутри окна уборка не повторяется, вышло %d", r.passes())

	c.advance(time.Minute)
	r.Log(t.Context(), log, slog.LevelWarn, "после окна", "отказ")
	assert.Equalf(t, 2, r.passes(), "по истечении окна таблица убирается снова")
	assert.Lessf(t, r.size(), maxKeys, "уборка после окна освобождает место отжившими ключами")
}

// Атрибуты записи принадлежат вызывающему: Log дописывает к ним число
// подавленных, и запись в запас ёмкости его среза (attrs...) переписала бы
// чужой массив — вызывающий видел бы лишний атрибут там, где его не клал.
func TestLogDoesNotWriteIntoCallersAttributes(t *testing.T) {
	var j journal
	c := newClock()
	r := New(time.Minute, c.Now)
	log := j.logger(slog.LevelInfo)

	owned := make([]slog.Attr, 1, 2)
	owned[0] = slog.String("route", "pub")
	for range 3 {
		r.Log(t.Context(), log, slog.LevelWarn, "k", "отказ", owned...)
	}
	c.advance(time.Minute)
	r.Log(t.Context(), log, slog.LevelWarn, "k", "отказ", owned...)

	got := j.records(t)
	require.Lenf(t, got, 2, "окно и следующее за ним — две записи, журнал: %v", got)
	require.EqualValuesf(t, 2, got[1]["suppressed"], "запись нового окна называет подавленные: %v", got[1])
	// Ёмкость 2 задана make(…, 1, 2) выше, чтение запаса за длиной — предмет проверки.
	spare := owned[:2][1] //nolint:gosec // G602: см. строку выше
	assert.Equalf(t, slog.Attr{}, spare,
		"запас ёмкости среза вызывающего обязан остаться нетронутым, а в нём %v", spare)
}

// Прореживатель один на процесс, и пишут в него горутины всех потребителей:
// ни одно событие не теряется из счёта (проходит или подавлено), а окно
// пропускает ровно одну запись. Гонки ловит детектор.
func TestRepeatsAreExactUnderConcurrentUse(t *testing.T) {
	const (
		writers = 8
		each    = 200
	)
	var j journal
	c := newClock()
	r := New(time.Minute, c.Now)
	log := j.logger(slog.LevelInfo)

	var wg sync.WaitGroup
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range each {
				r.Log(t.Context(), log, slog.LevelWarn, "общий", "отказ")
			}
		}()
	}
	wg.Wait()
	require.Lenf(t, j.records(t), 1, "окно пропускает ровно одну запись из %d событий", writers*each)

	c.advance(time.Minute)
	r.Log(t.Context(), log, slog.LevelWarn, "общий", "отказ")

	got := j.records(t)
	require.Lenf(t, got, 2, "следующее окно — вторая запись, журнал: %v", got)
	assert.EqualValuesf(t, writers*each-1, got[1]["suppressed"],
		"подавленные из всех горутин обязаны считаться без потерь: %v", got[1])
}
