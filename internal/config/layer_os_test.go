package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeFiles(t *testing.T, dir string, pairs ...string) {
	t.Helper()
	for i := 0; i+1 < len(pairs); i += 2 {
		path := filepath.Join(dir, pairs[i])
		require.NoErrorf(t, os.MkdirAll(filepath.Dir(path), 0o750), "каталог для %s", path)
		require.NoErrorf(t, os.WriteFile(path, []byte(pairs[i+1]), 0o600), "файл %s", path)
	}
}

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
	// Без бита x TempDir не удалить.
	t.Cleanup(func() { _ = os.Chmod(confD, 0o750) }) //nolint:gosec // G302: каталог, а не файл

	_, _, err := Load(filepath.Join(root, "etc", "config.toml"))

	require.Errorf(t, err, "нечитаемый каталог фрагментов обязан отвергаться")
	assert.Containsf(t, err.Error(), `include "conf.d/*.toml": каталог `+confD+" не читается",
		"отказ называет шаблон и каталог: %v", err)
}
