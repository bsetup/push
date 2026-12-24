package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadReadsKeyFileFromDisk(t *testing.T) {
	root := t.TempDir()
	secret := filepath.Join(root, "run", "secrets", "push")
	writeFiles(t, root,
		"etc/config.toml", keyFileMain(filepath.ToSlash(secret)),
		"run/secrets/push", key32+"\n",
	)

	cfg, _, err := Load(filepath.Join(root, "etc", "config.toml"))

	require.NoErrorf(t, err, "ключ из файла на диске обязан приниматься: %v", err)
	assert.Equalf(t, key32, tenantByID(t, cfg, "default").Key, "ключ — содержимое файла без перевода строки")
}

func TestUnreadableKeyFileIsRefused(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root читает файл без прав, отказа не будет")
	}
	root := t.TempDir()
	secret := filepath.Join(root, "run", "secrets", "push")
	writeFiles(t, root,
		"etc/config.toml", keyFileMain(filepath.ToSlash(secret)),
		"run/secrets/push", key32+"\n",
	)
	require.NoErrorf(t, os.Chmod(secret, 0o000), "права файла ключа")

	_, _, err := Load(filepath.Join(root, "etc", "config.toml"))

	require.Errorf(t, err, "нечитаемый файл ключа обязан отвергаться")
	assert.Containsf(t, err.Error(), `арендатор "default": key_file = "`+filepath.ToSlash(secret)+
		`": файл не читается: permission denied`, "отказ называет путь и причину: %v", err)
}

func TestKeyFileStatErrorNamesPathOnce(t *testing.T) {
	root := t.TempDir()
	secret := filepath.ToSlash(filepath.Join(root, "run", "secrets", "push", "key"))
	writeFiles(t, root,
		"etc/config.toml", keyFileMain(secret),
		"run/secrets/push", key32+"\n",
	)

	_, _, err := Load(filepath.Join(root, "etc", "config.toml"))

	require.Errorf(t, err, "путь под обычным файлом обязан отвергаться")
	assert.Containsf(t, err.Error(), `арендатор "default": key_file = "`+secret+`": файл не читается: not a directory`,
		"отказ называет путь и причину: %v", err)
	assert.NotContainsf(t, err.Error(), "stat ", "причина — без пути fsys: %v", err)
}
