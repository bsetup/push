package tenant

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Колонки защиты публикации читаются из таблицы как есть: способ — строкой,
// секрет — Secret; итоговый способ проставляет реестр.
func TestSQLSourceReadsPublishColumns(t *testing.T) {
	table := &fakeTable{}
	table.set(
		publishRow("portal-a", regKey, true, config.PublishAuthBasic, secretA),
		publishRow("portal-b", regKey, true, "", ""),
	)

	loaded, err := NewSQLSource(table.open(t), config.Limits{}, nil).Load(t.Context())

	require.NoErrorf(t, err, "таблица с колонками защиты публикации читается")
	require.Lenf(t, loaded, 2, "обе строки прочитаны: %+v", loaded)
	assert.Equalf(t, config.PublishAuthBasic, loaded[0].PublishAuth, "способ из колонки publish_auth")
	assert.Equalf(t, []byte(secretA), loaded[0].PublishSecret.Bytes(), "секрет из колонки publish_secret")
	assert.Emptyf(t, loaded[1].PublishAuth, "пустая колонка — способ не объявлен")
	assert.Truef(t, loaded[1].PublishSecret.Empty(), "пустая колонка — секрета нет")
}

// Таблица, заведённая сборкой до 1.0.0, колонок защиты публикации не имеет, и
// миграция её не дополняет (ADR-0034): чтение — явный отказ, называющий
// причину и выход, а не «no such column» драйвера. Действующий снимок
// перечитывание не трогает.
func TestSQLSourceRefusesTableCreatedBeforePublishAuth(t *testing.T) {
	table := &fakeTable{}
	table.set(row("portal", regKey, true))
	r := NewRegistry(Default{Algo: "sha1"}, NewSQLSource(table.open(t), config.Limits{}, nil))
	require.NoErrorf(t, r.Reload(t.Context()), "таблица по схеме загружается")
	table.mu.Lock()
	table.legacy = true
	table.mu.Unlock()

	err := r.Reload(t.Context())

	require.Errorf(t, err, "таблица прежней сборки обязана отвергаться")
	assert.Containsf(t, err.Error(), "таблица арендаторов создана сборкой до 1.0.0", "отказ называет причину: %v", err)
	assert.Containsf(t, err.Error(), "пересоздайте её", "отказ называет выход: %v", err)
	assert.Containsf(t, err.Error(), "publish_auth и publish_secret", "отказ называет колонки: %v", err)
	assert.Containsf(t, err.Error(), "site/content/docs/configuration/params.md", "отказ указывает на схему: %v", err)
	assert.Containsf(t, err.Error(), "«Таблица tenants»", "отказ называет раздел со схемой: %v", err)
	assert.NotContainsf(t, err.Error(), "no such column", "текст драйвера заменён объяснением: %v", err)
	got, err := r.Resolve(t.Context(), Selector{})
	require.NoErrorf(t, err, "действует прежний снимок")
	assert.Equalf(t, "portal", got.ID, "обслуживается арендатор прежнего снимка")
}
