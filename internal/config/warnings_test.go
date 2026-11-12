package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func hasWarning(warnings []string, want string) bool {
	return slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, want) })
}

// Доверенные pub и stat на адресе, открытом всем сетям, — предупреждение, а
// не отказ: в контейнере и в топологии bitrix-env слушать шире loopback
// законно, если сеть закрыта снаружи (NFR-21). sub и rest — недоверенные,
// предупреждать о них нечего.
func TestTrustedRoutesOnWildcardAreWarned(t *testing.T) {
	cases := map[string]struct {
		address, routes string
		want            string
	}{
		"pub на 0.0.0.0":  {"0.0.0.0:9010", `"pub"`, "listener[0]: маршрут pub на 0.0.0.0:9010 открыт всем сетям"},
		"stat на [::]":    {"[::]:9010", `"rest","stat"`, "listener[0]: маршрут stat на [::]:9010 открыт всем сетям"},
		"pub без хоста":   {":9010", `"pub"`, "маршрут pub на :9010 открыт всем сетям"},
		"sub и rest":      {"0.0.0.0:8080", `"sub","rest"`, ""},
		"pub на loopback": {"127.0.0.1:9010", `"pub","stat"`, ""},
		"pub на адресе":   {"10.0.0.5:9010", `"pub","stat"`, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			src := "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[[listener]]\naddress=\"" + c.address +
				"\"\nroutes=[" + c.routes + "]\n"

			_, warnings, err := Parse([]byte(src), noEnv)

			require.NoErrorf(t, err, "предупреждение старт не блокирует")
			if c.want == "" {
				assert.Falsef(t, hasWarning(warnings, "открыт всем сетям"), "%s: предупреждать не о чем: %q", name, warnings)
				return
			}
			assert.Truef(t, hasWarning(warnings, c.want), "ожидалось предупреждение %q, получено: %q", c.want, warnings)
		})
	}
}

// security.key при явных [[tenant]] не действует: неявный default не
// создаётся (FR-45). При source = "sql" ключ становится default, если таблица
// пуста, — и предупреждать там не о чем.
func TestUnusedSecurityKeyIsWarned(t *testing.T) {
	src := "[store]\ndsn=\"x.db\"\n[security]\nkey=\"k\"\n[[tenant]]\nid=\"a\"\nkey=\"k2\"\n"
	_, warnings, err := Parse([]byte(src), noEnv)
	require.NoError(t, err)
	assert.Truef(t, hasWarning(warnings, "security.key не действует"), "предупреждения: %q", warnings)

	_, warnings, err = Parse([]byte(src+"[tenants]\nsource=\"sql\"\ndsn=\"t.db\"\n"), noEnv)
	require.NoError(t, err)
	assert.Falsef(t, hasWarning(warnings, "security.key не действует"),
		"при source = sql [[tenant]] не читаются, а ключ — default пустой таблицы: %q", warnings)
}

// source = "sql" значит «вместо [[tenant]]»: арендаторы файла не читаются, и
// молча это происходить не должно.
func TestTenantsIgnoredBySQLSourceAreWarned(t *testing.T) {
	src := "[store]\ndsn=\"x.db\"\n[tenants]\nsource=\"sql\"\ndsn=\"t.db\"\n[[tenant]]\nid=\"a\"\nkey=\"k\"\n"

	_, warnings, err := Parse([]byte(src), noEnv)

	require.NoError(t, err)
	assert.Truef(
		t,
		hasWarning(warnings, `tenants.source = "sql": [[tenant]] из файла не читаются`),
		"предупреждения: %q",
		warnings,
	)
}

// Переменная BSPUSH_, не соответствующая ни одному ключу, не действует — и
// оператор узнаёт об этом предупреждением, а не по поведению (П8-07). Индекс
// слушателя за пределами файла — то же самое: переменная не действует.
func TestLoadWarnsAboutUnknownEnvironmentVariables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n"+
		"[[tenant]]\nid=\"a\"\nkey=\"k2\"\n"), 0o600))
	t.Setenv("BSPUSH_LIMITS_MAX_PAYLAOD", "1")
	t.Setenv("BSPUSH_LISTENER_5_ADDRESS", "127.0.0.1:1")
	t.Setenv("BSPUSH_LOG_LEVEL", "debug")
	t.Setenv("BSPUSH_LISTENER_1_ADDRESS", "127.0.0.1:0")
	t.Setenv("BSPUSH_TENANT_0_LIMITS_MAX_PAYLOAD", "100")

	cfg, warnings, err := Load(path)

	require.NoError(t, err)
	assert.Equalf(t, "debug", cfg.Log.Level, "известная переменная действует")
	assert.Truef(t, hasWarning(warnings, "BSPUSH_LIMITS_MAX_PAYLAOD не соответствует"), "опечатка: %q", warnings)
	assert.Truef(t, hasWarning(warnings, "BSPUSH_LISTENER_5_ADDRESS не соответствует"), "индекс вне файла: %q", warnings)
	for _, known := range []string{"BSPUSH_LOG_LEVEL ", "BSPUSH_LISTENER_1_ADDRESS ", "BSPUSH_TENANT_0_LIMITS_MAX_PAYLOAD "} {
		assert.Falsef(t, hasWarning(warnings, known), "%s — известная переменная: %q", known, warnings)
	}
}

// Опечатка в имени переменной — частая причина отказа конфигурации: ключ
// подписи, записанный как BSPUSH_SECURTY_KEY, не доходит до конфигурации, и
// старт отказывает по NFR-18. Предупреждение о переменной обязано прийти и
// вместе с отказом — иначе причина отказа не видна вовсе (П8-07).
func TestLoadWarnsAboutUnknownEnvironmentVariablesAlongWithRefusal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[store]\ndsn=\"/tmp/s.db\"\n"), 0o600))
	t.Setenv("BSPUSH_SECURTY_KEY", "ключ-портала")

	_, warnings, err := Load(path)

	require.Errorf(t, err, "без ключа подписи конфигурация отвергается")
	assert.Containsf(t, err.Error(), "NFR-18", "отказ называет причину: %v", err)
	assert.Truef(t, hasWarning(warnings, "BSPUSH_SECURTY_KEY не соответствует"),
		"вместе с отказом приходит предупреждение об опечатке: %q", warnings)
}

// Файл, не разобранный как TOML, не говорит, сколько в нём слушателей и
// арендаторов, — и сверять с ним переменные нечем: законная
// BSPUSH_LISTENER_0_ADDRESS не должна выглядеть опечаткой рядом с отказом
// разбора.
func TestLoadDoesNotGuessUnknownVariablesForBrokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[security\nkey = \"k\"\n"), 0o600))
	t.Setenv("BSPUSH_LISTENER_0_ADDRESS", "127.0.0.1:18080")

	_, warnings, err := Load(path)

	require.Errorf(t, err, "битый TOML отвергается")
	assert.Containsf(t, err.Error(), "разбор TOML", "отказ называет причину: %v", err)
	assert.Emptyf(t, warnings, "предупреждений о переменных при неразобранном файле нет: %q", warnings)
}

// Шина на Redis — умолчание самого режима single: пресет заводит её заранее,
// чтобы переход к cluster не трогал конфигурацию шины (configs/single.toml,
// docs/architecture.md §3.1). Предупреждение «внешняя шина не даёт выигрыша»
// на пресете и примере compose §3.4 противоречило бы им (рецензия шага 26). У
// standalone, где шина — local, Redis назван явно, и предупреждение остаётся.
func TestRedisBusWarnsOnlyWhereItIsNotTheModeDefault(t *testing.T) {
	single := "[server]\nmode=\"single\"\n[security]\nkey=\"k\"\n[store]\ndriver=\"redis\"\ndsn=\"redis://h/0\"\n" +
		"[bus]\ndsn=\"redis://h/0\"\n[presence]\ndsn=\"redis://h/1\"\n"
	_, warnings, err := Parse([]byte(single), noEnv)
	require.NoErrorf(t, err, "режим single с Redis конфигурация рабочая")
	assert.Falsef(t, containsSubstring(warnings, "внешняя шина"),
		"режим single со своей шиной на Redis не предупреждает: %v", warnings)

	standalone := "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[bus]\ndriver=\"redis\"\ndsn=\"redis://h/0\"\n"
	_, warnings, err = Parse([]byte(standalone), noEnv)
	require.NoErrorf(t, err, "standalone с Redis-шиной — рабочая конфигурация")
	assert.Truef(t, containsSubstring(warnings, "внешняя шина"),
		"standalone с явно названной Redis-шиной предупреждает: %v", warnings)
}

// Ключ подписи задаёт портал (pull.signature_key), и отказать ему сервер не
// вправе — но короткий ключ подбирается быстрее, и эксплуатант узнаёт об этом
// предупреждением (ADR-0060, СК-24). Длина — в байтах, граница 32 —
// включительно. security.key, который не действует при явных [[tenant]], и
// [[tenant]], которых не читает source = "sql", о длине не предупреждают: о
// них уже сказано, что они не действуют.
func TestShortSigningKeysAreWarned(t *testing.T) {
	const short = "0123456789abcdef0123456789abcde" // 31 байт
	cases := []struct {
		name, src, want string
	}{
		{"security.key в 31 байт", "[security]\nkey=\"" + short + "\"\n", "security.key короче 32 байт"},
		{"security.key в 32 байта", "[security]\nkey=\"" + key32 + "\"\n", ""},
		{"ключ арендатора в 31 байт", "[[tenant]]\nid=\"a\"\nkey=\"" + short + "\"\n", `ключ арендатора "a" короче 32 байт`},
		{"ключ арендатора в 32 байта", "[[tenant]]\nid=\"a\"\nkey=\"" + key32 + "\"\n", ""},
		{"недействующий security.key", "[security]\nkey=\"k\"\n[[tenant]]\nid=\"a\"\nkey=\"" + key32 + "\"\n", ""},
		{"арендатор при source = sql", "[security]\nkey=\"" + key32 + "\"\n[tenants]\nsource=\"sql\"\ndsn=\"t.db\"\n" +
			"[[tenant]]\nid=\"a\"\nkey=\"k\"\n", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, warnings, err := Parse([]byte("[store]\ndsn=\"/tmp/s.db\"\n"+c.src), noEnv)

			require.NoErrorf(t, err, "короткий ключ портала — предупреждение, а не отказ")
			if c.want == "" {
				assert.Falsef(t, hasWarning(warnings, "короче 32 байт"), "предупреждать о длине не о чем: %q", warnings)
				return
			}
			assert.Truef(t, hasWarning(warnings, c.want), "ожидалось предупреждение %q, получено: %q", c.want, warnings)
			assert.Falsef(t, hasWarning(warnings, short), "предупреждение не цитирует ключ: %q", warnings)
		})
	}
}

// Заданный диагностический ключ подписывает каналы всех арендаторов
// (ADR-0028), и предупреждение об этом звучит всегда, а не только при
// совпадении с боевым ключом: в бою его оставляют пустым (СК-45).
func TestConfiguredTestKeyIsAlwaysWarned(t *testing.T) {
	src := "[store]\ndsn=\"/tmp/s.db\"\n[security]\nkey=\"" + key32 + "-основной\"\ntest_key=\"" + key32 + "-стенд\"\n"

	_, warnings, err := Parse([]byte(src), noEnv)

	require.NoErrorf(t, err, "длинный test_key, отличный от боевого, принимается")
	assert.Truef(t, hasWarning(warnings, "security.test_key задан: им подписываются каналы всех арендаторов"),
		"заданный test_key обязан предупреждать: %q", warnings)
	assert.Falsef(t, hasWarning(warnings, key32), "предупреждение не цитирует ключ: %q", warnings)

	_, warnings, err = Parse([]byte("[store]\ndsn=\"/tmp/s.db\"\n[security]\nkey=\""+key32+"\"\n"), noEnv)
	require.NoError(t, err)
	assert.Falsef(t, hasWarning(warnings, "security.test_key"), "без test_key предупреждать не о чем: %q", warnings)
}

// Включённый профилировщик без служебного слушателя не поднимается — и
// молчать об этом нельзя (СК-426). С заданным адресом предупреждать не о чем.
func TestPprofWithoutServiceListenerIsWarned(t *testing.T) {
	base := "[store]\ndsn=\"/tmp/s.db\"\n[security]\nkey=\"" + key32 + "\"\n[observability]\npprof_enabled=true\n"

	_, warnings, err := Parse([]byte(base+"address=\"\"\n"), noEnv)
	require.NoErrorf(t, err, "предупреждение старт не блокирует")
	assert.Truef(t, hasWarning(warnings, "профилировщик не поднимется: служебный слушатель не задан"),
		"pprof без observability.address обязан предупреждать: %q", warnings)

	_, warnings, err = Parse([]byte(base+"address=\"127.0.0.1:9090\"\n"), noEnv)
	require.NoError(t, err)
	assert.Falsef(t, hasWarning(warnings, "профилировщик не поднимется"), "слушатель задан: %q", warnings)
}

// Сеть /0 в trusted_proxies — доверие X-Forwarded-For любого клиента: адрес
// журнала, ключ ограничителя и предел соединений адреса выбирает клиент
// (СК-427, в стиле СК-30). Узкая сеть прокси предупреждения не вызывает.
func TestTrustedProxiesCoveringEveryAddressAreWarned(t *testing.T) {
	for list, want := range map[string]bool{
		`["0.0.0.0/0"]`:             true,
		`["10.0.1.2/32", "::/0"]`:   true,
		`["10.0.0.0/8", "::1/128"]`: false,
		`["127.0.0.1/32"]`:          false,
	} {
		t.Run(list, func(t *testing.T) {
			src := "[store]\ndsn=\"/tmp/s.db\"\n[security]\nkey=\"" + key32 + "\"\ntrusted_proxies=" + list + "\n"

			_, warnings, err := Parse([]byte(src), noEnv)

			require.NoErrorf(t, err, "предупреждение старт не блокирует")
			assert.Equalf(t, want, hasWarning(warnings, "доверие X-Forwarded-For любого клиента"),
				"trusted_proxies = %s: предупреждения %q", list, warnings)
		})
	}
}

// IsShortSigningKey — правило «слабый ключ» для ключей файла и таблицы
// арендаторов: короче MinKeyBytes в байтах и принятый правилами ADR-0006.
// Отвергнутый ключ о длине не предупреждает — о нём скажет сам отказ.
func TestIsShortSigningKey(t *testing.T) {
	for name, tc := range map[string]struct {
		key  string
		want bool
	}{
		"31 байт":               {key: strings.Repeat("k", MinKeyBytes-1), want: true},
		"32 байта":              {key: strings.Repeat("k", MinKeyBytes), want: false},
		"15 кириллических букв": {key: strings.Repeat("ё", 15), want: true},
		"16 кириллических букв": {key: strings.Repeat("ё", 16), want: false},
		"пустой":                {key: "", want: false},
		"пробелы":               {key: "   ", want: false},
		"плейсхолдер":           {key: "CHANGE-ME", want: false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equalf(t, tc.want, IsShortSigningKey(tc.key), "ключ %q (%d байт)", tc.key, len(tc.key))
		})
	}
}
