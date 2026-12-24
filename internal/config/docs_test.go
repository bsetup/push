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

// tenant[].limits.* описывает лимиты одной карточкой.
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

func TestEveryKeyIsDocumentedInConfigurationReference(t *testing.T) {
	name := filepath.Join("..", "..", "site", "content", "docs", "configuration", "params.md")
	body, err := os.ReadFile(name)
	require.NoErrorf(t, err, "справочник %s обязан читаться", name)

	cards := make(map[string]int)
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
			cards[key]++
		}
	}

	paths := keyPaths(reflect.TypeOf(Config{}), "")
	require.GreaterOrEqualf(t, len(paths), 50, "ключей схемы найдено %d — обход тегов сломался", len(paths))
	for _, p := range paths {
		assert.Equalf(t, 1, cards[p], "у ключа %s должна быть ровно одна карточка, найдено %d", p, cards[p])
	}
}

// Без тега TOML читает поле по имени, но сверка и наследование его пропускают.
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
