package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeFiles кладёт файлы в каталог dir: пары «путь от dir — содержимое».
func writeFiles(t *testing.T, dir string, pairs ...string) {
	t.Helper()
	for i := 0; i+1 < len(pairs); i += 2 {
		path := filepath.Join(dir, pairs[i])
		require.NoErrorf(t, os.MkdirAll(filepath.Dir(path), 0o750), "каталог для %s", path)
		require.NoErrorf(t, os.WriteFile(path, []byte(pairs[i+1]), 0o600), "файл %s", path)
	}
}

// Относительный шаблон include отсчитывается от каталога основного файла, а
// не от рабочего каталога: сервис, запущенный из любого каталога, читает
// одни и те же фрагменты. Files называет файлы абсолютными путями, по которым
// эксплуатант найдёт их сам.
func TestRelativeIncludeResolvesAgainstMainFile(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root,
		"etc/config.toml", baseMain,
		"etc/conf.d/a.toml", "[log]\nlevel = \"warn\"\n",
		"work/conf.d/a.toml", "[log]\nlevel = \"error\"\n",
	)
	t.Chdir(filepath.Join(root, "work"))

	cfg, warnings, err := Load(filepath.Join("..", "etc", "config.toml"))

	require.NoErrorf(t, err, "конфигурация по относительному пути: %v", err)
	assert.Emptyf(t, warnings, "предупреждать не о чем: %q", warnings)
	assert.Equalf(t, "warn", cfg.Log.Level, "фрагмент — из etc/conf.d, а не из conf.d рабочего каталога")
	files := cfg.Files()
	require.Lenf(t, files, 2, "основной файл и фрагмент: %q", files)
	for i, want := range []string{"etc/config.toml", "etc/conf.d/a.toml"} {
		assert.Truef(t, filepath.IsAbs(files[i]), "путь %q абсолютный", files[i])
		assert.Equalf(t, filepath.FromSlash(want), files[i][len(files[i])-len(want):], "файл %d — %s", i, want)
	}
}

// Симлинк в каталоге фрагментов разыменовывается: фрагмент, общий для
// нескольких установок, кладут ссылкой.
func TestFragmentSymlinkIsFollowed(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root,
		"etc/config.toml", baseMain,
		"shared/log.toml", "[log]\nlevel = \"debug\"\n",
	)
	require.NoErrorf(t, os.MkdirAll(filepath.Join(root, "etc", "conf.d"), 0o750), "каталог фрагментов")
	link := filepath.Join(root, "etc", "conf.d", "log.toml")
	require.NoErrorf(t, os.Symlink(filepath.Join(root, "shared", "log.toml"), link), "ссылка на фрагмент")

	cfg, _, err := Load(filepath.Join(root, "etc", "config.toml"))

	require.NoErrorf(t, err, "фрагмент по ссылке: %v", err)
	assert.Equalf(t, "debug", cfg.Log.Level, "фрагмент по ссылке наложен")
}

// Каталог фрагментов, который нельзя прочитать, отвергается, а не читается
// как пустой набор: иначе сервис стартовал бы без настроек, которые положил
// эксплуатант, и не сказал бы об этом.
func TestUnreadableIncludeDirectoryIsRefused(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root читает каталог без прав, отказа не будет")
	}
	root := t.TempDir()
	writeFiles(t, root,
		"etc/config.toml", baseMain,
		"etc/conf.d/a.toml", "[log]\nlevel = \"warn\"\n",
	)
	confD := filepath.Join(root, "etc", "conf.d")
	require.NoErrorf(t, os.Chmod(confD, 0o000), "права каталога")
	// Каталогу без бита x TempDir не удалить; 0o750 — права каталога из
	// writeFiles.
	t.Cleanup(func() { _ = os.Chmod(confD, 0o750) }) //nolint:gosec // G302: каталог, а не файл

	_, _, err := Load(filepath.Join(root, "etc", "config.toml"))

	require.Errorf(t, err, "нечитаемый каталог фрагментов обязан отвергаться")
	assert.Containsf(t, err.Error(), `include "conf.d/*.toml": каталог `+confD+" не читается",
		"отказ называет шаблон и каталог: %v", err)
}
