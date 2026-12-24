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

const etcDir = "etc/bsetup-pushd"

const mainConfig = etcDir + "/config.toml"

// Ключ достаточно длинный, чтобы не создавать предупреждение ADR-0060.
const testKey = "ключ-подписи-портала-для-тестов-раскладки"

func readSource(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.FromSlash(name))
	require.NoErrorf(t, err, "поставляемый файл build/package/%s", name)
	return string(body)
}

func readSample(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "configs", filepath.FromSlash(name)))
	require.NoErrorf(t, err, "образец configs/%s", name)
	return string(body)
}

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

func defaultTenantFile(key string) string {
	return "[[tenant]]\nid = \"default\"\nkey = \"" + key + "\"\n"
}

// Новые поля config.Config сравниваются здесь или перечисляются в notCompared.
type settings struct {
	Server        config.Server
	Listeners     []config.Listener
	Paths         config.Paths
	Security      config.Security
	Tenants       config.Tenants
	TenantList    []config.Tenant
	Store         config.Driver
	Bus           config.Bus
	Presence      config.Driver
	Limits        config.Limits
	Log           config.Log
	Observability config.Observability
}

var notCompared = map[string]string{
	"Include": "шаблоны фрагментов — устройство раскладки: у конфигурации из одного файла их нет",
}

func settingsOf(c config.Config) settings {
	s := settings{
		Server: c.Server, Listeners: c.Listeners, Paths: c.Paths, Security: c.Security, Tenants: c.Tenants,
		Store: c.Store, Bus: c.Bus, Presence: c.Presence,
		Limits: c.Limits, Log: c.Log, Observability: c.Observability,
	}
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

// Неэкспортированные поля описывают загрузку, а не поведение арендатора.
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

func tenantOrigins(c config.Config) map[string]string {
	origins := map[string]string{}
	for _, t := range c.TenantList {
		origins[t.ID] = t.Origin()
	}
	return origins
}

func joined(warnings []string) string { return strings.Join(warnings, "\n") }
