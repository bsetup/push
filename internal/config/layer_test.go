package config

import (
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// etcDir — каталог основного файла в тестовых файловых системах: тот же, что
// у пакета, чтобы пути в ожиданиях читались как настоящие.
const etcDir = "etc/bsetup-pushd/"

// mainFile — путь основного файла в тестовых файловых системах.
const mainFile = etcDir + "config.toml"

// includeConfD — include основного файла, как в conffile пакета.
const includeConfD = "include = [\"conf.d/*.toml\"]\n"

// layout строит файловую систему из пар «путь от каталога основного файла —
// содержимое».
func layout(pairs ...string) fstest.MapFS {
	fsys := fstest.MapFS{}
	for i := 0; i+1 < len(pairs); i += 2 {
		fsys[etcDir+pairs[i]] = &fstest.MapFile{Data: []byte(pairs[i+1])}
	}
	return fsys
}

// Таблица фрагмента сливается с таблицей основного файла по ключам: ключ,
// которого фрагмент не называет, остаётся из основного, — иначе фрагмент
// ради одного ключа обязан был бы повторять всю секцию. Встроенная таблица —
// такая же таблица. Арендатор наследует уже слитые [limits] (FR-44).
func TestFragmentTablesMergeKeyByKey(t *testing.T) {
	fsys := layout(
		"config.toml", includeConfD+
			"[server]\nread_header_timeout = \"7s\"\nidle_timeout = \"60s\"\n"+
			"[store]\ndsn = \"/tmp/s.db\"\n"+
			"[observability]\naddress = \"127.0.0.1:19090\"\n"+
			"[limits]\nmax_payload = 4096\n"+
			defaultTenant(key32)+"[tenant.limits]\nmax_messages_per_request = 7\n",
		"conf.d/50-tuning.toml", "observability = { pprof_enabled = true }\n"+
			"[server]\nidle_timeout = \"90s\"\n"+
			"[store]\nop_timeout = \"2s\"\n"+
			"[limits]\nmessage_ttl = \"2h\"\nmax_messages_per_request = 50\n",
	)

	cfg, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "основной файл с фрагментом обязан собираться: %v", err)
	assert.Equalf(t, 7*time.Second, cfg.Server.ReadHeaderTimeout.Duration(), "server.read_header_timeout — из основного")
	assert.Equalf(t, 90*time.Second, cfg.Server.IdleTimeout.Duration(), "server.idle_timeout — из фрагмента")
	assert.Equalf(t, "/tmp/s.db", cfg.Store.DSN, "store.dsn — из основного")
	assert.Equalf(t, 2*time.Second, cfg.Store.OpTimeout.Duration(), "store.op_timeout — из фрагмента")
	assert.Equalf(t, "127.0.0.1:19090", cfg.Observability.Address, "observability.address — из основного")
	assert.Truef(t, cfg.Observability.PprofEnabled, "встроенная таблица фрагмента сливается по ключам")
	assert.Equalf(t, 4096, cfg.Limits.MaxPayload, "limits.max_payload — из основного")
	assert.Equalf(t, 2*time.Hour, cfg.Limits.MessageTTL.Duration(), "limits.message_ttl — из фрагмента")
	require.Lenf(t, cfg.TenantList, 1, "арендатор основного файла")
	own := cfg.TenantList[0].Limits
	assert.Equalf(t, 4096, own.MaxPayload, "арендатор наследует max_payload основного файла")
	assert.Equalf(t, 2*time.Hour, own.MessageTTL.Duration(), "арендатор наследует message_ttl фрагмента")
	assert.Equalf(t, 7, own.MaxMessagesPerRequest, "собственный лимит арендатора сильнее общего из фрагмента")
	assert.Equalf(t, []string{mainFile, etcDir + "conf.d/50-tuning.toml"}, cfg.Files(), "прочитанные файлы по порядку")
}

// Массив из фрагмента заменяет массив основного файла целиком: у элементов
// массива нет имён, и слитый по номеру [[listener]] собрал бы слушателя из
// двух файлов — TLS слушателя основного файла достался бы слушателю
// фрагмента. Сертификата из основного файла нет на диске: просочись он —
// валидатор отверг бы конфигурацию.
func TestFragmentArraysReplaceMainArraysWholesale(t *testing.T) {
	fsys := layout(
		"config.toml", includeConfD+
			"[security]\ntrusted_proxies = [\"10.0.0.0/8\", \"127.0.0.1/32\"]\n"+
			"[observability]\npprof_allow = [\"10.1.0.0/16\"]\n"+
			"[store]\ndsn = \"/tmp/s.db\"\n"+
			"[[listener]]\naddress = \"0.0.0.0:8443\"\nroutes = [\"sub\"]\n"+
			"[listener.tls]\ncert_file = \"/nonexistent/cert.pem\"\nkey_file = \"/nonexistent/key.pem\"\n"+
			"[[listener]]\naddress = \"127.0.0.1:9010\"\nroutes = [\"pub\", \"rest\"]\n"+
			defaultTenant(key32),
		"conf.d/listeners.toml", "[security]\ntrusted_proxies = [\"192.168.0.0/16\"]\n"+
			"[observability]\npprof_allow = []\n"+
			"[[listener]]\naddress = \"127.0.0.1:8010\"\nroutes = [\"sub\", \"pub\", \"rest\"]\n",
	)

	cfg, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "TLS основного файла не доходит до слушателя фрагмента: %v", err)
	assert.Equalf(t, []Listener{{Address: "127.0.0.1:8010", Routes: []string{"sub", "pub", "rest"}}}, cfg.Listeners,
		"[[listener]] фрагмента заменяет оба слушателя основного файла, ничего у них не взяв")
	assert.Equalf(t, []string{"192.168.0.0/16"}, cfg.Security.TrustedProxies, "список фрагмента заменяет список целиком")
	assert.Emptyf(t, cfg.Observability.PprofAllow, "пустой список фрагмента тоже заменяет список основного")
}

// Пресет режима подставляет драйвер только там, где его не назвал ни один
// файл: драйвер из фрагмента сильнее пресета, а режим из фрагмента выбирает
// пресет для драйверов, которых не назвал никто.
func TestFragmentDriverBeatsModePreset(t *testing.T) {
	fsys := layout(
		"config.toml", includeConfD+"[server]\nmode = \"standalone\"\n[store]\ndsn = \"/tmp/s.db\"\n"+defaultTenant(key32),
		"conf.d/mode.toml", "[server]\nmode = \"single\"\n[bus]\ndsn = \"redis://h:6379/0\"\n"+
			"[presence]\ndriver = \"memory\"\n",
	)

	cfg, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "режим и драйвер из фрагмента: %v", err)
	assert.Equalf(t, ModeSingle, cfg.Server.Mode, "режим — из фрагмента")
	assert.Equalf(t, DriverMemory, cfg.Presence.Name, "драйвер фрагмента сильнее пресета single")
	assert.Equalf(t, DriverRedis, cfg.Bus.Name, "незаданный драйвер берётся из пресета режима фрагмента")
	assert.Equalf(t, DriverSQLite, cfg.Store.Name, "store.driver — пресет single")
}

// Окружение накладывается на уже слитую конфигурацию: индекс слушателя —
// номер в итоговом массиве, то есть во фрагменте, заменившем массив
// основного файла, а переменная слушателя, которого после слияния нет, не
// действует и вызывает предупреждение. Арендатора основного файла
// переменные находят по id, его лимиты наследуют [limits] фрагмента.
func TestEnvironmentAddressesMergedConfiguration(t *testing.T) {
	fsys := layout(
		"config.toml", includeConfD+"[store]\ndsn = \"/tmp/s.db\"\n"+
			"[[listener]]\naddress = \"127.0.0.1:18080\"\nroutes = [\"sub\"]\n"+
			"[[listener]]\naddress = \"127.0.0.1:19010\"\nroutes = [\"pub\", \"rest\"]\n"+
			defaultTenant(""),
		"conf.d/one.toml", "[limits]\nmax_payload = 2048\n"+
			"[[listener]]\naddress = \"127.0.0.1:28080\"\nroutes = [\"sub\", \"pub\"]\n",
	)
	vars := []string{
		"BSPUSH_LISTENER_0_ADDRESS", "127.0.0.1:18010",
		"BSPUSH_LISTENER_1_ADDRESS", "127.0.0.1:19011",
		"BSPUSH_TENANT_DEFAULT_KEY", key32,
		"BSPUSH_TENANT_DEFAULT_LIMITS_MESSAGE_TTL", "1h",
	}

	cfg, warnings, err := LoadFS(fsys, mainFile, env(vars...), environ(vars...))

	require.NoErrorf(t, err, "переменные окружения поверх слитой конфигурации: %v", err)
	assert.Equalf(t, []Listener{{Address: "127.0.0.1:18010", Routes: []string{"sub", "pub"}}}, cfg.Listeners,
		"BSPUSH_LISTENER_0_ADDRESS меняет адрес слушателя фрагмента, маршруты — его же")
	assert.Truef(t, hasWarning(warnings, "BSPUSH_LISTENER_1_ADDRESS не соответствует ни одному ключу"),
		"второго слушателя после слияния нет, и переменная о нём — предупреждение: %q", warnings)
	tn := tenantByID(t, cfg, "default")
	assert.Equalf(t, key32, tn.Key, "BSPUSH_TENANT_DEFAULT_KEY находит арендатора основного файла")
	assert.Equalf(t, 2048, tn.Limits.MaxPayload, "арендатор наследует max_payload фрагмента")
	assert.Equalf(t, time.Hour, tn.Limits.MessageTTL.Duration(), "собственный лимит арендатора — из окружения")
}

// include задаёт только файл: окружение набора файлов не меняет, и
// BSPUSH_INCLUDE — переменная, не соответствующая ни одному ключу.
func TestIncludeIsNotSetByEnvironment(t *testing.T) {
	vars := []string{"BSPUSH_INCLUDE", "conf.d/*.toml"}
	fsys := layout(
		"config.toml", "[store]\ndsn = \"/tmp/s.db\"\n"+defaultTenant(key32),
		"conf.d/log.toml", "[log]\nlevel = \"debug\"\n",
	)

	cfg, warnings, err := LoadFS(fsys, mainFile, env(vars...), environ(vars...))

	require.NoErrorf(t, err, "конфигурация без include: %v", err)
	assert.Equalf(t, []string{mainFile}, cfg.Files(), "BSPUSH_INCLUDE фрагментов не читает")
	assert.Equalf(t, "info", cfg.Log.Level, "фрагмент не прочитан — уровень журнала по умолчанию")
	assert.Truef(t, hasWarning(warnings, "BSPUSH_INCLUDE не соответствует ни одному ключу"),
		"о переменной include предупреждение: %q", warnings)
}

// Parse разбирает содержимое без файловой системы, и фрагментов ему читать
// неоткуда: include отвергается, а не пропускается молча — пропущенный
// фрагмент оставил бы конфигурацию без его настроек.
func TestParseRefusesInclude(t *testing.T) {
	for name, include := range map[string]string{
		"шаблон":        includeConfD,
		"пустой список": "include = []\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(include+"[store]\ndsn = \"/tmp/s.db\"\n"+defaultTenant(key32)), noEnv)

			require.Errorf(t, err, "include в Parse обязан отвергаться")
			assert.Containsf(t, err.Error(), "include: фрагменты читает только загрузка", "отказ называет причину: %v", err)
		})
	}
}

// environ строит перечень окружения «имя=значение» из пар.
func environ(pairs ...string) []string {
	out := make([]string, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, pairs[i]+"="+pairs[i+1])
	}
	return out
}
