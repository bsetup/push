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

// Каждый ключ схемы имеет ровно одну карточку в тематических главах
// справочника. Упоминание ключа в указателе или тексте не заменяет карточку.
func TestEveryKeyIsDocumentedInConfigurationReference(t *testing.T) {
	root := filepath.Join("..", "..", "docs", "configuration", "params")
	cards := make(map[string][]string)
	for _, file := range []string{"server", "network", "tenants", "backends", "limits", "observability"} {
		name := filepath.Join(root, file+".md")
		body, err := os.ReadFile(name)
		require.NoErrorf(t, err, "глава справочника %s обязана читаться", name)
		var fence string
		for line := range strings.SplitSeq(string(body), "\n") {
			trimmed := strings.TrimSpace(line)
			if fence != "" {
				if strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed, fence[:1]) == "" {
					fence = ""
				}
				continue
			}
			if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
				fence = trimmed[:len(trimmed)-len(strings.TrimLeft(trimmed, trimmed[:1]))]
				continue
			}
			heading, ok := strings.CutPrefix(line, "### `")
			key, closed := strings.CutSuffix(heading, "`")
			if ok && closed && !strings.ContainsRune(key, '`') {
				cards[key] = append(cards[key], name)
			}
		}
	}

	paths := keyPaths(reflect.TypeOf(Config{}), "")
	require.GreaterOrEqualf(t, len(paths), 50, "ключей схемы найдено %d — обход тегов сломался", len(paths))
	for _, p := range paths {
		assert.Lenf(t, cards[p], 1, "у ключа %s должна быть ровно одна карточка, найдены в %v", p, cards[p])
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
			name := f.Tag.Get("toml")
			if f.Anonymous && name == "" {
				walk(f.Type, path)
				continue
			}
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
