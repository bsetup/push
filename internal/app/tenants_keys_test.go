package app

import (
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Ключи арендаторов из таблицы валидатор не видит, и о ключе короче 32 байт
// (ADR-0060) предупреждает источник — в логгер вызывающего, а не в
// slog.Default(): serve и inspect собирают свои логгеры, и запись, ушедшая мимо
// них, пропала бы из журнала, который читает эксплуатант (СК-425, СК-404).
// Повторная загрузка той же таблицы записи не добавляет.
func TestLoadTenantsWarnsAboutShortTableKeyInCallersLogger(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "tenants.db")
	db := openTenantsFile(t, dsn)
	// Ключ строки таблицы тестового помощника — «ключ», восемь байт.
	insertTenantRow(t, db, "portal-a", "client-a")
	insertTenantRow(t, db, "portal-b", "client-b")

	out := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(out, nil))

	registry, closeTenants, err := loadTenants(
		t.Context(),
		tenantsRunConfig(t, config.TenantSourceSQL, dsn, "30s"),
		readWrite,
		logger,
	)
	require.NoErrorf(t, err, "загрузка арендаторов из таблицы обязана проходить")
	defer closeTenants()
	require.NoErrorf(t, registry.Reload(t.Context()), "перезагрузка той же таблицы обязана проходить")
	require.NoErrorf(t, registry.Reload(t.Context()), "и ещё одна")

	require.NotEmptyf(t, out.String(), "предупреждение источника обязано дойти до логгера вызывающего")
	found := logRecords(t, out.String(), "ключ арендатора из таблицы короче допустимого")
	require.Lenf(t, found, 2, "по записи на арендатора, а не на каждое чтение таблицы; лог: %q", out.String())
	assert.Equalf(t, "WARN", found[0]["level"], "короткий ключ — предупреждение")
	assert.ElementsMatchf(t, []any{"portal-a", "portal-b"}, []any{found[0]["tenant"], found[1]["tenant"]},
		"запись называет арендатора")
	assert.NotContainsf(t, out.String(), `"ключ"`, "значение ключа в журнал не попадает (NFR-22)")
}
