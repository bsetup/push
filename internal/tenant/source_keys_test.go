package tenant

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// recorder собирает записи журнала источника: JSON-хендлер в буфер, затем
// разбор по строкам. Своего хендлера не пишем — формат записи тот, что видит
// эксплуатант.
type recorder struct{ buf bytes.Buffer }

func (r *recorder) logger() *slog.Logger { return slog.New(slog.NewJSONHandler(&r.buf, nil)) }

func (r *recorder) records(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(r.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		require.NoErrorf(t, json.Unmarshal([]byte(line), &rec), "запись журнала обязана быть JSON: %q", line)
		out = append(out, rec)
	}
	return out
}

// Ключи арендаторов из таблицы валидатор конфигурации не видит, и о ключе
// короче config.MinKeyBytes (ADR-0060) предупреждает источник. Граница — в
// байтах: 31 предупреждает, 32 и 33 — нет; кириллица весит вдвое.
func TestSQLSourceWarnsAboutShortKeyFromTable(t *testing.T) {
	cases := []struct {
		name string
		key  string
		warn bool
	}{
		{name: "31 байт", key: strings.Repeat("k", config.MinKeyBytes-1), warn: true},
		{name: "32 байта", key: strings.Repeat("k", config.MinKeyBytes), warn: false},
		{name: "33 байта", key: strings.Repeat("k", config.MinKeyBytes+1), warn: false},
		{name: "15 букв кириллицы — 30 байт", key: strings.Repeat("ё", 15), warn: true},
		{name: "16 букв кириллицы — 32 байта", key: strings.Repeat("ё", 16), warn: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			table := &fakeTable{}
			table.set(row("portal-a", tc.key, true))
			var rec recorder
			src := NewSQLSource(table.open(t), config.Limits{}, rec.logger())

			_, err := src.Load(t.Context())
			require.NoErrorf(t, err, "загрузка валидной таблицы обязана проходить")

			records := rec.records(t)
			if !tc.warn {
				assert.Emptyf(t, records, "ключ в %d байт не слабый, записи быть не должно: %v", len(tc.key), records)
				return
			}
			require.Lenf(t, records, 1, "слабый ключ в %d байт обязан дать ровно одну запись: %v", len(tc.key), records)
			assert.Equalf(t, "WARN", records[0]["level"], "запись о слабом ключе — предупреждение")
			assert.Equalf(t, "portal-a", records[0]["tenant"], "запись обязана называть арендатора")
			assert.NotContainsf(t, rec.buf.String(), tc.key, "значение ключа в запись не попадает (NFR-22)")
		})
	}
}

// Цикл перезагрузки читает таблицу каждые tenants.reload_interval, а
// предупреждение пишется один раз на арендатора и смену ключа: повторное чтение
// того же слабого ключа записи не добавляет. Ключ, ставший длинным,
// забывается, и вернувшийся слабый предупредит снова.
func TestSQLSourceWarnsOncePerTenantAndKeyChange(t *testing.T) {
	weak := strings.Repeat("a", 20)
	table := &fakeTable{}
	var rec recorder
	src := NewSQLSource(table.open(t), config.Limits{}, rec.logger())
	load := func(rows ...[]driver.Value) int {
		t.Helper()
		table.set(rows...)
		_, err := src.Load(t.Context())
		require.NoErrorf(t, err, "загрузка валидной таблицы обязана проходить")
		return len(rec.records(t))
	}

	assert.Equalf(t, 1, load(row("portal-a", weak, true)), "первая загрузка — предупреждение")
	for range 5 {
		require.Equalf(t, 1, load(row("portal-a", weak, true)),
			"повторное чтение того же слабого ключа записи не добавляет")
	}
	assert.Equalf(t, 2, load(row("portal-a", weak+"b", true)), "смена ключа на другой слабый — новое предупреждение")
	assert.Equalf(t, 2, load(row("portal-a", strings.Repeat("z", config.MinKeyBytes), true)),
		"ключ, ставший достаточным, предупреждения не вызывает")
	assert.Equalf(
		t,
		3,
		load(row("portal-a", weak, true)),
		"слабый ключ, вернувшийся после длинного, — снова предупреждение",
	)
	assert.Equalf(t, 4, load(row("portal-a", weak, true), row("portal-b", weak, true)),
		"второй арендатор с тем же слабым ключом — своё предупреждение, не одно на ключ")
}

// Отключённый арендатор не обслуживается и его ключ не действует: предупреждения
// о нём нет, как у ключей файла (ADR-0060). Ключ, который отвергают правила
// ADR-0006 (пустой, из пробелов, плейсхолдер), о длине не предупреждает: о нём
// скажет отказ загрузки.
func TestSQLSourceDoesNotWarnAboutUnusedOrRejectedKeys(t *testing.T) {
	table := &fakeTable{}
	table.set(
		row("portal-off", "short", false),
		row("portal-blank", "   ", true),
		row("portal-placeholder", "CHANGE-ME", true),
		row("portal-empty", "", true),
	)
	var rec recorder
	src := NewSQLSource(table.open(t), config.Limits{}, rec.logger())

	_, err := src.Load(t.Context())
	require.NoErrorf(t, err, "загрузка отдаёт строки как есть, отказ ключей — дело реестра")

	assert.Emptyf(t, rec.records(t), "предупреждать не о чем: %v", rec.records(t))
}
