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

func TestTenantsIgnoredBySQLSourceAreWarned(t *testing.T) {
	src := "[store]\ndsn=\"x.db\"\n[tenants]\nsource=\"sql\"\ndsn=\"t.db\"\n[[tenant]]\nid=\"a\"\nkey=\"k\"\n"

	_, warnings, err := Parse([]byte(src), noEnv)

	require.NoError(t, err)
	assert.Truef(t, hasWarning(warnings, `tenants.source = "sql": [[tenant]] основного файла не действуют`),
		"предупреждения: %q", warnings)

	_, warnings, err = LoadFS(layout("config.toml", src), mainFile, noEnv, nil)

	require.NoError(t, err)
	assert.Truef(t, hasWarning(warnings, `tenants.source = "sql": [[tenant]] основного файла `+mainFile+` не действуют`),
		"предупреждение называет основной файл: %q", warnings)
}

func TestLoadWarnsAboutUnknownEnvironmentVariables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(oneTenant+"publish_auth=\"network\"\n[store]\ndsn=\"/tmp/s.db\"\n"+
		"[[tenant]]\nid=\"a\"\nkey=\"k2\"\npublish_auth=\"network\"\n"), 0o600))
	t.Setenv("BSPUSH_LIMITS_MAX_PAYLAOD", "1")
	t.Setenv("BSPUSH_LISTENER_5_ADDRESS", "127.0.0.1:1")
	t.Setenv("BSPUSH_LOG_LEVEL", "debug")
	t.Setenv("BSPUSH_LISTENER_1_ADDRESS", "127.0.0.1:0")
	t.Setenv("BSPUSH_TENANT_A_LIMITS_MAX_PAYLOAD", "100")

	cfg, warnings, err := Load(path)

	require.NoError(t, err)
	assert.Equalf(t, "debug", cfg.Log.Level, "известная переменная действует")
	assert.Truef(t, hasWarning(warnings, "BSPUSH_LIMITS_MAX_PAYLAOD не соответствует"), "опечатка: %q", warnings)
	assert.Truef(t, hasWarning(warnings, "BSPUSH_LISTENER_5_ADDRESS не соответствует"), "индекс вне файла: %q", warnings)
	for _, known := range []string{"BSPUSH_LOG_LEVEL ", "BSPUSH_LISTENER_1_ADDRESS ", "BSPUSH_TENANT_A_LIMITS_MAX_PAYLOAD "} {
		assert.Falsef(t, hasWarning(warnings, known), "%s — известная переменная: %q", known, warnings)
	}
}

func TestLoadWarnsAboutUnknownEnvironmentVariablesAlongWithRefusal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[store]\ndsn=\"/tmp/s.db\"\n"+defaultTenant("")), 0o600))
	t.Setenv("BSPUSH_TENANT_DEFALT_KEY", "ключ-портала")

	_, warnings, err := Load(path)

	require.Errorf(t, err, "без ключа подписи конфигурация отвергается")
	assert.Containsf(t, err.Error(), `арендатор "default": key: ключ подписи пуст`, "отказ называет причину: %v", err)
	assert.Truef(t, hasWarning(warnings, "BSPUSH_TENANT_DEFALT_KEY не соответствует"),
		"вместе с отказом приходит предупреждение об опечатке: %q", warnings)
}

func TestLoadDoesNotGuessUnknownVariablesForBrokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[store\ndsn = \"x.db\"\n"), 0o600))
	t.Setenv("BSPUSH_LISTENER_0_ADDRESS", "127.0.0.1:18080")

	_, warnings, err := Load(path)

	require.Errorf(t, err, "битый TOML отвергается")
	assert.Containsf(t, err.Error(), "разбор TOML", "отказ называет причину: %v", err)
	assert.Emptyf(t, warnings, "предупреждений о переменных при неразобранном файле нет: %q", warnings)
}

func TestRedisBusWarnsOnlyWhereItIsNotTheModeDefault(t *testing.T) {
	single := "[server]\nmode=\"single\"\n" + oneTenant + "[store]\ndriver=\"redis\"\ndsn=\"redis://h/0\"\n" +
		"[bus]\ndsn=\"redis://h/0\"\n[presence]\ndsn=\"redis://h/1\"\n"
	_, warnings, err := Parse([]byte(single), noEnv)
	require.NoErrorf(t, err, "режим single с Redis конфигурация рабочая")
	assert.Falsef(t, containsSubstring(warnings, "внешняя шина"),
		"режим single со своей шиной на Redis не предупреждает: %v", warnings)

	standalone := oneTenant + "[store]\ndsn=\"/tmp/s.db\"\n[bus]\ndriver=\"redis\"\ndsn=\"redis://h/0\"\n"
	_, warnings, err = Parse([]byte(standalone), noEnv)
	require.NoErrorf(t, err, "standalone с Redis-шиной — рабочая конфигурация")
	assert.Truef(t, containsSubstring(warnings, "внешняя шина"),
		"standalone с явно названной Redis-шиной предупреждает: %v", warnings)
}

func TestShortSigningKeysAreWarned(t *testing.T) {
	const short = "0123456789abcdef0123456789abcde" // 31 байт
	cases := []struct {
		name, src, want string
	}{
		{"ключ арендатора в 31 байт", "[[tenant]]\nid=\"a\"\nkey=\"" + short + "\"\n", `арендатор "a": ключ короче 32 байт`},
		{"ключ арендатора в 32 байта", "[[tenant]]\nid=\"a\"\nkey=\"" + key32 + "\"\n", ""},
		{"арендатор при source = sql", "[tenants]\nsource=\"sql\"\ndsn=\"t.db\"\n[[tenant]]\nid=\"a\"\nkey=\"k\"\n", ""},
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

func TestConfiguredTestKeyIsAlwaysWarned(t *testing.T) {
	src := "[store]\ndsn=\"/tmp/s.db\"\n" + defaultTenant(key32+"-основной") +
		"[security]\ntest_key=\"" + key32 + "-стенд\"\n"

	_, warnings, err := Parse([]byte(src), noEnv)

	require.NoErrorf(t, err, "длинный test_key, отличный от боевого, принимается")
	assert.Truef(t, hasWarning(warnings, "security.test_key задан: им подписываются каналы всех арендаторов"),
		"заданный test_key обязан предупреждать: %q", warnings)
	assert.Falsef(t, hasWarning(warnings, key32), "предупреждение не цитирует ключ: %q", warnings)

	_, warnings, err = Parse([]byte("[store]\ndsn=\"/tmp/s.db\"\n"+defaultTenant(key32)), noEnv)
	require.NoError(t, err)
	assert.Falsef(t, hasWarning(warnings, "security.test_key"), "без test_key предупреждать не о чем: %q", warnings)
}

func TestPprofWithoutServiceListenerIsWarned(t *testing.T) {
	base := "[store]\ndsn=\"/tmp/s.db\"\n" + defaultTenant(key32) + "[observability]\npprof_enabled=true\n"

	_, warnings, err := Parse([]byte(base+"address=\"\"\n"), noEnv)
	require.NoErrorf(t, err, "предупреждение старт не блокирует")
	assert.Truef(t, hasWarning(warnings, "профилировщик не поднимется: служебный слушатель не задан"),
		"pprof без observability.address обязан предупреждать: %q", warnings)

	_, warnings, err = Parse([]byte(base+"address=\"127.0.0.1:9090\"\n"), noEnv)
	require.NoError(t, err)
	assert.Falsef(t, hasWarning(warnings, "профилировщик не поднимется"), "слушатель задан: %q", warnings)
}

func TestTrustedProxiesCoveringEveryAddressAreWarned(t *testing.T) {
	for list, want := range map[string]bool{
		`["0.0.0.0/0"]`:             true,
		`["10.0.1.2/32", "::/0"]`:   true,
		`["10.0.0.0/8", "::1/128"]`: false,
		`["127.0.0.1/32"]`:          false,
	} {
		t.Run(list, func(t *testing.T) {
			src := "[store]\ndsn=\"/tmp/s.db\"\n" + defaultTenant(key32) + "[security]\ntrusted_proxies=" + list + "\n"

			_, warnings, err := Parse([]byte(src), noEnv)

			require.NoErrorf(t, err, "предупреждение старт не блокирует")
			assert.Equalf(t, want, hasWarning(warnings, "доверие X-Forwarded-For любого клиента"),
				"trusted_proxies = %s: предупреждения %q", list, warnings)
		})
	}
}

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
