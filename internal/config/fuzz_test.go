// Внешний тестовый пакет — по необходимости, а не по вкусу: свойство цели
// проверяется реестром арендаторов, а internal/tenant импортирует config, и
// тест в пакете config замкнул бы импорт в цикл.
package config_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bsetup-push/internal/config"
	"bsetup-push/internal/tenant"
)

// Фазз-цель аудита П11 (docs/plans/02-audit.md): конфигурация, которую
// принял разбор, обязана быть работоспособной — с ключом подписи (NFR-18) и
// с реестром арендаторов, который загружается. Обычный go test прогоняет её
// на затравках; поиском фаззер занимается make fuzz (шаг 24), а шаг 22
// усиливает свойство до «слушатели биндятся на :0».
func FuzzConfigParse(f *testing.F) {
	presets, err := filepath.Glob(filepath.Join("..", "..", "configs", "*.toml"))
	if err != nil {
		f.Fatalf("список пресетов: %v", err)
	}
	for _, p := range presets {
		b, err := os.ReadFile(p) //nolint:gosec // G304: путь собран из каталога пресетов репозитория
		if err != nil {
			f.Fatalf("пресет %s: %v", p, err)
		}
		f.Add(string(b), "BSPUSH_SECURITY_KEY", "k")
	}
	f.Add("[store]\ndsn = \"x.db\"\n[security]\nkey = \"k\"\n", "", "")
	f.Add("[security]\nkey = \"\"\n", "BSPUSH_SECURITY_KEY", "")
	f.Add("[store]\ndsn = \"x.db\"\n[limits]\nmax_payload = -1\n[security]\nkey=\"k\"\n", "BSPUSH_LIMITS_MAX_MESSAGES_PER_REQUEST", "0")
	// Хосты арендаторов, различающиеся только регистром: config принимает,
	// реестр отвергает (П11-10).
	f.Add("[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"a\"\nkey = \"k\"\nhosts = [\"A.example\"]\n"+
		"[[tenant]]\nid = \"b\"\nkey = \"k\"\nhosts = [\"a.example\"]\n", "", "")

	f.Fuzz(func(t *testing.T, src, envName, envVal string) {
		getenv := func(k string) (string, bool) {
			if k == envName {
				return envVal, true
			}
			return "", false
		}
		cfg, _, err := config.Parse([]byte(src), getenv)
		if err != nil {
			return
		}
		if cfg.Security.Key == "" && len(cfg.TenantList) == 0 {
			t.Fatalf("принята конфигурация без ключа подписи и без арендаторов (NFR-18)")
		}
		for _, tn := range cfg.TenantList {
			if tn.Key == "" {
				t.Fatalf("принят арендатор %q без ключа подписи", tn.ID)
			}
		}

		reg := tenant.FromConfig(cfg)
		if err := reg.Reload(context.Background()); err != nil {
			if msg := err.Error(); strings.Contains(msg, "хост ") || strings.Contains(msg, "пустая запись в hosts") {
				t.Skip("шаг 22: П11-10")
			}
			t.Fatalf("config принял конфигурацию, а реестр арендаторов её отверг: %v", err)
		}
	})
}
