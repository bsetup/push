// Внешний тестовый пакет — по необходимости, а не по вкусу: свойство цели
// проверяется реестром арендаторов, а internal/tenant импортирует config, и
// тест в пакете config замкнул бы импорт в цикл.
package config_test

import (
	"context"
	"crypto/tls"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bsetup-push/internal/config"
	"bsetup-push/internal/tenant"
)

// Фазз-цель: конфигурация, которую принял разбор, обязана быть
// работоспособной — с арендатором и его ключом подписи (NFR-18, ADR-0067), с
// реестром арендаторов, который загружается, и со слушателями, которые
// биндятся. Обычный go test прогоняет её на затравках; поиском фаззер
// занимается make fuzz.
func FuzzConfigParse(f *testing.F) {
	presets, err := filepath.Glob(filepath.Join("..", "..", "configs", "*.toml"))
	if err != nil {
		f.Fatalf("список пресетов: %v", err)
	}
	for _, p := range presets {
		b, err := os.ReadFile(p)
		if err != nil {
			f.Fatalf("пресет %s: %v", p, err)
		}
		f.Add(string(b), "BSPUSH_TENANT_DEFAULT_KEY", "k")
	}
	f.Add("[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"default\"\nkey = \"k\"\n", "", "")
	f.Add("[[tenant]]\nid = \"default\"\nkey = \"\"\n", "BSPUSH_TENANT_DEFAULT_KEY", "")
	// Без [[tenant]] арендаторов даёт только таблица: config такое принимает,
	// а пустую таблицу отвергает реестр при старте (ADR-0067).
	f.Add("[store]\ndsn = \"x.db\"\n[tenants]\nsource = \"both\"\ndsn = \"t.db\"\n", "BSPUSH_TENANT_DEFAULT_KEY", "k")
	f.Add("[security]\nkey = \"k\"\n[store]\ndsn = \"x.db\"\n", "", "")
	f.Add(
		"[store]\ndsn = \"x.db\"\n[limits]\nmax_payload = -1\n[[tenant]]\nid=\"default\"\nkey=\"k\"\n",
		"BSPUSH_LIMITS_MAX_MESSAGES_PER_REQUEST",
		"0",
	)
	// Хосты арендаторов, различающиеся только регистром: config когда-то
	// принимал, а реестр отвергал.
	f.Add("[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"a\"\nkey = \"k\"\nhosts = [\"A.example\"]\n"+
		"[[tenant]]\nid = \"b\"\nkey = \"k\"\nhosts = [\"a.example\"]\n", "", "")
	// Один адрес под разными записями: config когда-то принимал, а bind
	// при старте отказывал.
	f.Add("[[tenant]]\nid = \"default\"\nkey = \"k\"\n[store]\ndsn = \"x.db\"\n"+
		"[observability]\naddress = \"127.0.0.1:19091\"\n"+
		"[[listener]]\naddress = \"localhost:18081\"\nroutes = [\"sub\"]\n"+
		"[[listener]]\naddress = \"0.0.0.0:19091\"\nroutes = [\"pub\"]\n", "BSPUSH_LISTENER_1_ADDRESS", "127.0.0.1:18081")
	f.Add(
		"[[tenant]]\nid = \"default\"\nkey = \"k\"\n[store]\ndsn = \"x.db\"\n[[listener]]\naddress = \"[::1]:18081\"\nroutes = [\"sub\"]\n",
		"BSPUSH_OBSERVABILITY_ADDRESS",
		"localhost:18081",
	)

	ipv6 := loopbackIPv6()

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
		if len(cfg.TenantList) == 0 {
			if cfg.Tenants.Source == config.TenantSourceConfig {
				t.Fatalf("принята конфигурация без арендаторов и без таблицы арендаторов (NFR-18, ADR-0067)")
			}
			return // арендаторов даёт только таблица, а её здесь нет
		}
		// [[tenant]] при sql не действуют: процесс их не загружает, и правила
		// защиты публикации валидатор к ним не применяет, — свойство «config
		// принял, реестр принял» к ним неприложимо. Слушатели от источника
		// арендаторов не зависят и проверяются при любом.
		if cfg.Tenants.Source != config.TenantSourceSQL {
			reg := tenant.FromConfig(cfg)
			if err := reg.Reload(context.Background()); err != nil {
				t.Fatalf("config принял конфигурацию, а реестр арендаторов её отверг: %v", err)
			}
		}

		bindListeners(t, cfg, ipv6)
	})
}

// bindListeners биндит каждый адрес конфигурации с портом 0 и загружает пары
// TLS — ровно то, что сделал бы старт serve, но без занятых портов
// машины. Адрес, которого на этой машине нет (чужой IP, имя хоста), биндить
// нечем: про него свойство одно — разбор его принял.
func bindListeners(t *testing.T, cfg config.Config, ipv6 bool) {
	t.Helper()
	addresses := []string{cfg.Observability.Address}
	for _, l := range cfg.Listeners {
		addresses = append(addresses, l.Address)
		if l.TLS.CertFile != "" {
			if _, err := tls.LoadX509KeyPair(l.TLS.CertFile, l.TLS.KeyFile); err != nil {
				t.Fatalf("config принял пару TLS слушателя %s, а загрузить её нельзя: %v", l.Address, err)
			}
		}
	}
	for _, address := range addresses {
		if address == "" {
			continue // служебный слушатель выключен
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			t.Fatalf("config принял адрес %q, который не разбирается: %v", address, err)
		}
		if !localHost(host, ipv6) {
			continue
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			t.Fatalf("config принял адрес %q, а слушатель на нём с портом 0 не биндится: %v", address, err)
		}
		_ = ln.Close()
	}
}

// localHost отвечает, есть ли такой адрес на любой машине: wildcard, петлевой
// литерал или localhost. Петля IPv6 бывает выключена в контейнере — тогда её
// проверка пропускается.
func localHost(host string, ipv6 bool) bool {
	if host == "" || strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	if addr.Is6() && !ipv6 {
		return false
	}
	return addr.IsUnspecified() || addr.IsLoopback() && (addr.Is6() || addr == netip.MustParseAddr("127.0.0.1"))
}

func loopbackIPv6() bool {
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}
