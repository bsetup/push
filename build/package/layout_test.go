package packaging

import (
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// etcDir — каталог конфигурации пакета и образа в файловой системе теста:
// раскладка та же, что на машине, — основной файл, conf.d и tenants.d рядом
// с ним, — без «/» в начале, как пути fs.FS.
const etcDir = "etc/bsetup-pushd"

// mainConfig — основной файл раскладки, путь для config.LoadFS.
const mainConfig = etcDir + "/config.toml"

// testKey — ключ подписи портала в тестах раскладки: не короче 32 байт, и
// предупреждения о коротком ключе (ADR-0060) не мешают проверять остальные.
const testKey = "ключ-подписи-портала-для-тестов-раскладки"

// readSource — поставляемый файл по пути от build/package.
func readSource(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.FromSlash(name))
	require.NoErrorf(t, err, "поставляемый файл build/package/%s", name)
	return string(body)
}

// readSample — образец configs/ по пути от корня configs.
func readSample(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "configs", filepath.FromSlash(name)))
	require.NoErrorf(t, err, "образец configs/%s", name)
	return string(body)
}

// layout — /etc/bsetup-pushd с основным файлом main и файлами files (путь от
// etcDir → содержимое). conf.d и tenants.d есть всегда, как после postinst
// и в образе: пустой каталог — норма, а не предупреждение.
func layout(main string, files map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{
		mainConfig:            {Data: []byte(main), Mode: 0o640},
		etcDir + "/conf.d":    {Mode: fs.ModeDir | 0o750},
		etcDir + "/tenants.d": {Mode: fs.ModeDir | 0o750},
	}
	for name, body := range files {
		fsys[path.Join(etcDir, name)] = &fstest.MapFile{Data: []byte(body), Mode: 0o640}
	}
	return fsys
}

// load собирает раскладку так, как её соберёт сервер, с окружением env:
// перечень переменных — тот же, по нему приходят предупреждения о
// неизвестных BSPUSH_*.
func load(fsys fs.FS, env map[string]string) (config.Config, []string, error) {
	getenv := func(name string) (string, bool) {
		v, ok := env[name]
		return v, ok
	}
	var environ []string
	for _, name := range slices.Sorted(maps.Keys(env)) {
		environ = append(environ, name+"="+env[name])
	}
	return config.LoadFS(fsys, mainConfig, getenv, environ)
}

// defaultTenantFile — tenants.d/default.toml, как его пишет postinst, но с
// ключом key вместо случайного.
func defaultTenantFile(key string) string {
	return "[[tenant]]\nid = \"default\"\nkey = \"" + key + "\"\n"
}

// settings — то, что конфигурация задаёт процессу, без сведений о файлах:
// какие файлы прочитаны и откуда пришёл арендатор, знает только загрузка, а
// здесь сравнивается поведение — конфигурация, собранная из раскладки, и
// разобранная из одного файла. Поля названы, как в config.Config: каждое
// экспортированное поле Config либо сравнивается здесь, либо названо в
// notCompared с причиной (TestSettingsCoverEveryConfigField).
type settings struct {
	Server        config.Server
	Listeners     []config.Listener
	Paths         config.Paths
	Security      config.Security
	Tenants       config.Tenants
	TenantList    []config.Tenant
	Store         config.Driver
	Bus           config.Driver
	Presence      config.Driver
	Limits        config.Limits
	Log           config.Log
	Observability config.Observability
}

// notCompared — поля config.Config, которых в settings нет, с причиной.
var notCompared = map[string]string{
	"Include": "шаблоны фрагментов — устройство раскладки: у конфигурации из одного файла их нет",
}

func settingsOf(c config.Config) settings {
	s := settings{
		Server: c.Server, Listeners: c.Listeners, Paths: c.Paths, Security: c.Security, Tenants: c.Tenants,
		Store: c.Store, Bus: c.Bus, Presence: c.Presence,
		Limits: c.Limits, Log: c.Log, Observability: c.Observability,
	}
	// Шаблоны файлов арендаторов — устройство раскладки, как Include;
	// арендаторы из них сравниваются в TenantList.
	s.Tenants.Include = nil
	// «Нет доверенных сетей» — и пустой список, и отсутствие ключа.
	if len(s.Security.TrustedProxies) == 0 {
		s.Security.TrustedProxies = nil
	}
	for _, t := range c.TenantList {
		s.TenantList = append(s.TenantList, exported(t))
	}
	return s
}

// exported — копия v только с экспортированными полями: неэкспортированные
// (файл, объявивший арендатора, ключи лимитов, заданные им самим) говорят о
// загрузке, а не о поведении, и у арендатора из одного файла другие.
func exported[T any](v T) T {
	var out T
	src, dst := reflect.ValueOf(v), reflect.ValueOf(&out).Elem()
	for i := range src.NumField() {
		if src.Type().Field(i).IsExported() {
			dst.Field(i).Set(src.Field(i))
		}
	}
	return out
}

// Сравнение раскладки с пресетом не теряет настроек молча: новое
// экспортированное поле config.Config, которого нет ни в settings, ни в
// notCompared, — провал, пока кто-то не решит, сравнивать ли его. Так
// tenants.reload_interval выпадал из сравнения, пока settings собирали из
// полей Tenants по одному.
func TestSettingsCoverEveryConfigField(t *testing.T) {
	compared := map[string]bool{}
	for f := range reflect.TypeFor[settings]().Fields() {
		compared[f.Name] = true
	}
	fields := map[string]bool{}
	for f := range reflect.TypeFor[config.Config]().Fields() {
		if !f.IsExported() {
			continue
		}
		fields[f.Name] = true
		_, skipped := notCompared[f.Name]
		assert.NotEqualf(t, compared[f.Name], skipped,
			"поле config.Config.%s обязано быть ровно в одном месте: в settings или в notCompared с причиной", f.Name)
	}
	for name := range compared {
		assert.Truef(t, fields[name], "settings.%s — не поле config.Config: имена полей совпадают", name)
	}
	for name, why := range notCompared {
		assert.Truef(t, fields[name], "notCompared.%s — не поле config.Config (%s)", name, why)
	}
}

// tenantOrigins — id арендатора → файл, который его объявил.
func tenantOrigins(c config.Config) map[string]string {
	origins := map[string]string{}
	for _, t := range c.TenantList {
		origins[t.ID] = t.Origin()
	}
	return origins
}

// joined — предупреждения одной строкой для сообщений об отказе.
func joined(warnings []string) string { return strings.Join(warnings, "\n") }
