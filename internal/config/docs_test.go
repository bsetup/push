package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// keyPaths — пути всех ключей схемы в записи справочника: секция.ключ,
// элемент массива таблиц — имя[]. Лимиты арендатора описаны одной строкой
// tenant[].limits.* — по ключам их перечисляет [limits]. Ключи встроенной
// структуры без тега — ключи той же таблицы: так их разбирает TOML ([bus]
// встраивает Driver).
func keyPaths(t reflect.Type, prefix string) []string {
	var paths []string
	for i := range t.NumField() {
		f := t.Field(i)
		name := f.Tag.Get("toml")
		if f.Anonymous && name == "" {
			paths = append(paths, keyPaths(f.Type, prefix)...)
			continue
		}
		if name == "" || name == "-" {
			continue
		}
		path := prefix + name
		ft := f.Type
		if ft.Kind() == reflect.Slice && ft.Elem().Kind() == reflect.Struct {
			paths = append(paths, keyPaths(ft.Elem(), path+"[].")...)
			continue
		}
		if ft.Kind() == reflect.Struct && ft != reflect.TypeOf(Duration(0)) {
			if path == "tenant[].limits" {
				paths = append(paths, path+".*")
				continue
			}
			paths = append(paths, keyPaths(ft, path+".")...)
			continue
		}
		paths = append(paths, path)
	}
	return paths
}

// Каждый ключ схемы описан в docs/configuration.md §5: ключ без строки в
// справочнике эксплуатант находит только чтением исходников. Тест сверяет
// схему из тегов toml с таблицами §5.
func TestEveryKeyIsDocumentedInConfigurationReference(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "configuration.md"))
	require.NoErrorf(t, err, "docs/configuration.md обязан читаться")
	from := strings.Index(string(doc), "## 5. Полный перечень ключей")
	to := strings.Index(string(doc), "## 6. Переменные окружения")
	require.Truef(t, from > 0 && to > from, "в configuration.md нет разделов 5 и 6")
	section := string(doc[from:to])

	paths := keyPaths(reflect.TypeOf(Config{}), "")
	require.GreaterOrEqualf(t, len(paths), 50, "ключей схемы найдено %d — обход тегов сломался", len(paths))
	for _, p := range paths {
		assert.Containsf(t, section, "`"+p+"`", "ключа %s нет в таблицах §5 docs/configuration.md", p)
	}
}

// Ключ схемы — тег toml поля: по нему справочник сверяется с кодом (тест
// выше), а наследование узнаёт ключи лимитов арендатора (overlayLimits). Поле
// без тега разборщик TOML находит по имени без учёта регистра, а обе сверки
// его пропускают молча. Встроенная структура тега не несёт: её ключи — ключи
// той же таблицы, и проверяются они.
func TestEverySchemaFieldHasTOMLTag(t *testing.T) {
	var walk func(rt reflect.Type, path string)
	walk = func(rt reflect.Type, path string) {
		for i := range rt.NumField() {
			f := rt.Field(i)
			if !f.IsExported() {
				continue
			}
			if f.Anonymous && f.Type.Kind() == reflect.Struct {
				walk(f.Type, path)
				continue
			}
			name := f.Tag.Get("toml")
			assert.NotEmptyf(t, name, "поле %s%s схемы без тега toml", path, f.Name)
			ft := f.Type
			if ft.Kind() == reflect.Slice {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				walk(ft, path+name+".")
			}
		}
	}
	walk(reflect.TypeOf(Config{}), "")
}
