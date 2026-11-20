package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Симлинк в каталоге файлов арендаторов разыменовывается: файл портала,
// общий для нескольких установок, кладут ссылкой. Арендатор помнит абсолютный
// путь ссылки в tenants.d, тот, что эксплуатант видит в каталоге.
func TestTenantFileSymlinkIsFollowed(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root,
		"etc/config.toml", tenantsMain,
		"shared/portal.toml", portal("shared"),
	)
	require.NoErrorf(t, os.MkdirAll(filepath.Join(root, "etc", "tenants.d"), 0o750), "каталог файлов арендаторов")
	link := filepath.Join(root, "etc", "tenants.d", "portal.toml")
	require.NoErrorf(t, os.Symlink(filepath.Join(root, "shared", "portal.toml"), link), "ссылка на файл арендаторов")

	cfg, _, err := Load(filepath.Join(root, "etc", "config.toml"))

	require.NoErrorf(t, err, "файл арендаторов по ссылке: %v", err)
	origin := tenantByID(t, cfg, "shared").Origin()
	assert.Truef(t, filepath.IsAbs(origin), "файл арендатора — абсолютным путём: %q", origin)
	assert.Equalf(t, link, origin, "файл арендатора — ссылка в tenants.d, а не её цель")
}

// Ошибки арендатора файла у Load называют файл абсолютным путём, который
// эксплуатант откроет сам, а относительный шаблон отсчитывается от каталога
// основного файла, а не от рабочего каталога.
func TestTenantFileErrorsNameAbsolutePath(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root,
		"etc/config.toml", tenantsMain,
		"etc/tenants.d/portals.toml", "[[tenant]]\nid = \"portal-a\"\nkey = \"\"\n",
		"work/tenants.d/portals.toml", portal("portal-a"),
	)
	t.Chdir(filepath.Join(root, "work"))

	_, _, err := Load(filepath.Join("..", "etc", "config.toml"))

	require.Errorf(t, err, "арендатор из etc/tenants.d без ключа обязан отвергаться")
	file := filepath.Join(root, "etc", "tenants.d", "portals.toml")
	assert.Containsf(t, err.Error(), `арендатор "portal-a" (`+file+"): key: ключ подписи пуст",
		"отказ называет абсолютный путь файла из каталога основного файла: %v", err)
}

// Каталог файлов арендаторов, который нельзя прочитать, отвергается, а не
// читается как пустой набор: иначе сервис стартовал бы без порталов, которые
// положил эксплуатант, и не сказал бы об этом.
func TestUnreadableTenantDirectoryIsRefused(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root читает каталог без прав, отказа не будет")
	}
	root := t.TempDir()
	writeFiles(t, root,
		"etc/config.toml", tenantsMain+portal("main"),
		"etc/tenants.d/a.toml", portal("a"),
	)
	dir := filepath.Join(root, "etc", "tenants.d")
	require.NoErrorf(t, os.Chmod(dir, 0o000), "права каталога")
	// Каталогу без бита x TempDir не удалить; 0o750 — права каталога из
	// writeFiles.
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) }) //nolint:gosec // G302: каталог, а не файл

	_, _, err := Load(filepath.Join(root, "etc", "config.toml"))

	require.Errorf(t, err, "нечитаемый каталог файлов арендаторов обязан отвергаться")
	assert.Containsf(t, err.Error(), `tenants.include "tenants.d/*.toml": каталог `+dir+" не читается",
		"отказ называет ключ, шаблон и каталог: %v", err)
}
