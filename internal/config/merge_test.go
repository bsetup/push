package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// valueForms — значения во всех записях TOML, которые принимает схема:
// шестнадцатеричное и восьмеричное целое, литеральная и многострочные строки,
// кириллица, кавычки, обратная черта и табуляция в строке, пустой массив,
// встроенные таблицы, массив встроенных таблиц и пустая встроенная таблица.
// Слитые файлы перекодируются в TOML (encodeMerged), и каждая запись обязана
// пережить это без потерь.
const valueForms = `limits = { max_payload = 0x800, message_ttl = '2h' }
listener = [
  { address = "127.0.0.1:18080", routes = ["sub"] },
  { address = "127.0.0.1:19010", routes = ['pub', "rest"], tls = {} },
]

[server]
max_header_bytes = 0o200000
read_header_timeout = """7s"""
instance_suffix = '''
node-1'''

[security]
trusted_proxies = []
test_key = "диагностический ключ \"в кавычках\" \\ и\tтабуляция"

[store]
dsn = '/tmp/дом "q".db'
`

// formsTenant — арендатор к valueForms: во фрагменте арендаторов не бывает, и
// он живёт в основном файле.
const formsTenant = "[[tenant]]\nid = \"default\"\nkey = \"" + key32 + "\"\nhosts = []\n" +
	"[tenant.limits]\nmax_payload = 1024\n"

// presetEnv — ключи арендаторов пресетов и выключенный TLS слушателя cluster:
// пресеты — шаблоны без ключей, а сертификата cluster на машине теста нет.
func presetEnv() func(string) (string, bool) {
	return env("BSPUSH_TENANT_DEFAULT_KEY", key32, "BSPUSH_TENANT_PORTAL_A_KEY", key32,
		"BSPUSH_TENANT_PORTAL_B_KEY", key32, "BSPUSH_LISTENER_0_TLS_CERT_FILE", "", "BSPUSH_LISTENER_0_TLS_KEY_FILE", "")
}

// withoutLayers — конфигурация без следов чтения файлов: include,
// tenants.include, списка файлов и файлов арендаторов у Parse нет.
func withoutLayers(cfg Config) Config {
	cfg.Include, cfg.Tenants.Include, cfg.files = nil, nil, nil
	for i := range cfg.TenantList {
		cfg.TenantList[i].origin = origin{}
	}
	return cfg
}

// Конфигурация, собранная из файла, совпадает с разобранной из того же
// содержимого: перекодирование слитых таблиц не теряет ни одной записи
// значения — ни у пресетов, ни у редких форм TOML.
func TestLayersKeepEveryValueForm(t *testing.T) {
	sources := map[string]string{"формы значений": valueForms + formsTenant}
	presets, globErr := filepath.Glob(filepath.Join("..", "..", "configs", "*.toml"))
	require.NoErrorf(t, globErr, "список пресетов")
	for _, p := range presets {
		sources[filepath.Base(p)] = string(mustRead(t, p))
	}

	for name, src := range sources {
		t.Run(name, func(t *testing.T) {
			want, _, err := Parse([]byte(src), presetEnv())
			require.NoErrorf(t, err, "%s разбирается: %v", name, err)

			got, _, err := LoadFS(fstest.MapFS{mainFile: {Data: []byte(src)}}, mainFile, presetEnv(), nil)

			require.NoErrorf(t, err, "%s собирается из файла: %v", name, err)
			assert.Equalf(t, want, withoutLayers(got), "%s: собранное из файла расходится с разобранным", name)
		})
	}
}

// Формы значений переживают и слияние: фрагмент с ними, наложенный на
// основной файл с арендатором, даёт ту же конфигурацию, что их общее
// содержимое одним файлом.
func TestFragmentKeepsEveryValueForm(t *testing.T) {
	want, _, err := Parse([]byte(valueForms+formsTenant), presetEnv())
	require.NoErrorf(t, err, "формы значений разбираются: %v", err)
	fsys := layout("config.toml", includeConfD+formsTenant, "conf.d/forms.toml", valueForms)

	got, _, err := LoadFS(fsys, mainFile, presetEnv(), nil)

	require.NoErrorf(t, err, "формы значений во фрагменте: %v", err)
	assert.Equalf(t, want, withoutLayers(got), "формы значений во фрагменте расходятся с одним файлом")
}

// Фазз-цель: конфигурация из одного файла собирается так же, как разобранное
// содержимое, — оба отказывают или оба принимают одну и ту же конфигурацию.
// Перекодирование слитых таблиц (encodeMerged) стоит на пути каждой загрузки,
// и запись TOML, которую оно исказило бы, нашлась бы здесь.
func FuzzLoadFSAgreesWithParse(f *testing.F) {
	presets, err := filepath.Glob(filepath.Join("..", "..", "configs", "*.toml"))
	if err != nil {
		f.Fatalf("список пресетов: %v", err)
	}
	for _, p := range presets {
		b, err := os.ReadFile(p)
		if err != nil {
			f.Fatalf("пресет %s: %v", p, err)
		}
		f.Add(string(b))
	}
	f.Add(valueForms + formsTenant)
	f.Add("[store]\ndsn = \"x.db\"\n" + oneTenant + "[tenant.limits]\nmax_payload = 5\n")
	f.Add(oneTenant + "[store]\ndsn = \"x.db\"\n[[listener]]\n[listener.tls]\n")

	f.Fuzz(func(t *testing.T, src string) {
		want, _, wantErr := Parse([]byte(src), presetEnv())
		if errors.Is(wantErr, errIncludeWithoutFiles) || errors.Is(wantErr, errTenantsIncludeWithoutFiles) {
			return // include и tenants.include читает только загрузка: сравнивать не с чем
		}
		// key_file и publish_secret_file тоже читает только загрузка: Parse их
		// отвергает всегда, а загрузка принимает, если файл найдётся в fsys, —
		// здесь это сам основной файл. Отказ Parse о файле секрета — строка
		// списка валидатора, а не обёрнутая ошибка, поэтому он узнаётся по
		// тексту.
		for _, kind := range secretKinds {
			if wantErr != nil && strings.Contains(wantErr.Error(), kind.errWithoutFiles().Error()) {
				return
			}
		}
		got, _, gotErr := LoadFS(fstest.MapFS{mainFile: {Data: []byte(src)}}, mainFile, presetEnv(), nil)
		if (wantErr == nil) != (gotErr == nil) {
			t.Fatalf("разбор и загрузка разошлись в отказе:\nParse: %v\nLoadFS: %v\n%s", wantErr, gotErr, src)
		}
		if wantErr == nil {
			require.Equalf(t, want, withoutLayers(got), "загрузка собрала не то, что разбор:\n%s", src)
		}
	})
}
