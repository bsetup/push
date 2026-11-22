package redis

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Записи шины о политике вытеснения Redis (bus_policy.go).
const (
	evictingBusPolicyRecord = "maxmemory-policy Redis шины вытесняет любые ключи, и поток шины тоже: " +
		"каждое вытеснение — Resync; в кластере — переподключение клиентов"
	hiddenBusPolicyRecord = "политика вытеснения Redis шины не проверена: CONFIG GET недоступен; " +
		"при maxmemory-policy allkeys-* каждое вытеснение потока шины — Resync; в кластере — переподключение клиентов"
)

// Любые ключи под давлением памяти вытесняет только семейство allkeys-*:
// noeviction и volatile-* ключей без срока — счётчика mid хранилища, потока
// шины — не трогают (политики — из документации maxmemory-policy Redis 7).
func TestPolicyEvictsAnyKeyOnlyUnderAllkeys(t *testing.T) {
	for policy, want := range map[string]bool{
		"allkeys-lru":     true,
		"allkeys-lfu":     true,
		"allkeys-random":  true,
		"noeviction":      false,
		"volatile-lru":    false,
		"volatile-lfu":    false,
		"volatile-random": false,
		"volatile-ttl":    false,
	} {
		assert.Equalf(t, want, evictsAny(policy), "maxmemory-policy %s: вытесняет ли она ключи без срока", policy)
	}
}

// Шина судит о политике вытеснения записью в журнал, а не отказом (ADR-0080,
// решение (г)): allkeys-* — warn с политикой и советом, политика, которую
// Redis не отдал, — info, годная — ничего. Пишет она только о новом ответе:
// соединений в пуле десятки, и ответ, уже записанный, повторно не пишется.
// Отказ связи ответом не считается: соединение отвергается, и проверку
// повторит следующее.
func TestBusPolicyIsWarnedOnlyWhenItEvictsAnyKey(t *testing.T) {
	hidden := fmt.Errorf("%w: NOPERM User bspush has no permissions to run the 'config|get' command",
		errPolicyHidden)
	for _, tc := range []struct {
		name   string
		policy string
		err    error
		stale  bool   // ответ уже записан
		record string // "" — записи нет
		level  string
	}{
		{name: "allkeys-lru", policy: "allkeys-lru", record: evictingBusPolicyRecord, level: "WARN"},
		{name: "allkeys-random", policy: "allkeys-random", record: evictingBusPolicyRecord, level: "WARN"},
		{name: "allkeys-lru уже записана", policy: "allkeys-lru", stale: true},
		{name: "noeviction", policy: "noeviction"},
		{name: "volatile-lru", policy: "volatile-lru"},
		{name: "CONFIG запрещён", err: hidden, record: hiddenBusPolicyRecord, level: "INFO"},
		{name: "CONFIG запрещён, уже записано", err: hidden, stale: true},
		{name: "связь оборвалась", err: io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := newLogBuffer()
			b := newOfflineBus(t, BusOptions{})
			b.log = logs.logger()

			err := b.notePolicy(tc.policy, tc.err, !tc.stale)

			if errors.Is(tc.err, io.EOF) {
				assert.ErrorIsf(t, err, io.EOF, "отказ связи отвергает соединение")
			} else {
				assert.NoErrorf(t, err, "ответ Redis (policy %q, отказ %v) соединение не отвергает", tc.policy, tc.err)
			}
			if tc.record == "" {
				assert.Zerof(t, logs.total(), "политика %q (отказ %v) записи не оставляет", tc.policy, tc.err)
				return
			}
			rec := logs.record(tc.record)
			require.NotNilf(t, rec, "политика %q (отказ %v) обязана оставлять запись", tc.policy, tc.err)
			assert.Equalf(t, tc.level, rec["level"], "уровень записи: %v", rec)
			assert.Equalf(t, 1, logs.total(), "запись одна")
			if tc.err != nil {
				assert.Containsf(t, rec["error"], "NOPERM", "запись несёт отказ Redis: %v", rec)
				return
			}
			assert.Equalf(t, tc.policy, rec["policy"], "запись называет политику: %v", rec)
			assert.Containsf(t, rec["advice"], "bus.retention", "совет называет объём потока: %v", rec)
		})
	}
}

// answer — последний ответ мастера Redis о политике, запомненный проверкой:
// политика или hiddenPolicy; known — ответ был.
func (c *policyCheck) answer() (seen string, known bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seen[0], c.known[0]
}
