package config

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// Разборщик может цитировать секреты; разрешаем только известные безопасные отказы.

// В поле пути по ошибке может оказаться сам секрет.
var secretFields = []string{"key", "key_file", "publish_secret", "publish_secret_file", "test_key", "dsn"}

// Список из TOML-тегов автоматически учитывает новые ключи схемы.
var plainFields = schemaFields(reflect.TypeFor[Config]())

// Длинные имена первыми: отказу нужен полный ключ строки.
var secretAssignment = regexp.MustCompile(
	`(?:^|[\s{,.])["']?(publish_secret_file|publish_secret|key_file|key|test_key|dsn)["']?\s*=`)

func parseError(src []byte, err error) error {
	var pe toml.ParseError
	if !errors.As(err, &pe) {
		return fmt.Errorf("разбор TOML: %w", err)
	}
	// ErrorWithPosition иначе напечатал бы исходные строки с секретами.
	bare := toml.ParseError{Message: pe.Message, Usage: pe.Usage, Position: pe.Position, LastKey: pe.LastKey}
	secret := secretAssignment.FindStringSubmatch(sourceLine(src, pe.Position.Line))
	// Отказ о escape цитирует строку целиком, включая возможный секрет.
	escape := strings.Contains(pe.Message, "hexadecimal digits after")
	// Цитируемый знак перевода строки — не многострочное значение.
	multiline := strings.Contains(pe.Message, "\n") ||
		strings.Contains(strings.ReplaceAll(pe.Message, `'\n'`, ""), `\n`) || strings.Contains(pe.Message, `"""`)
	secretPath := slices.ContainsFunc(strings.Split(pe.LastKey, "."), func(e string) bool {
		return slices.Contains(secretFields, strings.Trim(e, `"'`))
	})
	// Пустой LastKey означает отказ первой записи, который цитирует один знак.
	plain := pe.LastKey == "" || plainFields[lastElement(pe.LastKey)]
	if strings.HasPrefix(pe.Message, "Key '") || plain && !secretPath && !escape && !multiline && secret == nil {
		return fmt.Errorf("разбор TOML: %w", bare)
	}

	// После разобранного значения LastKey может называть таблицу, а не секретный ключ.
	key := pe.LastKey
	if !secretPath && !escape && !multiline && secret != nil {
		key = secret[1]
	}
	where := fmt.Sprintf("строка %d, столбец %d", pe.Position.Line, pe.Position.Col)
	if key != "" {
		where += fmt.Sprintf(", ключ %q", key)
	}
	hint := ""
	switch {
	case escape:
		hint = `; неверная escape-последовательность \x, \u или \U либо не закрыта """?`
	case multiline:
		hint = `; не закрыта многострочная строка """?`
	case key != "":
		hint = "; строку пишут в кавычках"
	}
	return fmt.Errorf("разбор TOML: %s: запись не по правилам TOML — текст разборщика не показывается, "+
		"в нём может быть секрет (NFR-22)%s", where, hint)
}

func lastElement(path string) string {
	return strings.Trim(path[strings.LastIndex(path, ".")+1:], `"'`)
}

func sourceLine(src []byte, n int) string {
	lines := strings.Split(string(src), "\n")
	if n < 1 || n > len(lines) {
		return ""
	}
	return lines[n-1]
}

func schemaFields(t reflect.Type) map[string]bool {
	fields := map[string]bool{}
	var walk func(reflect.Type)
	walk = func(t reflect.Type) {
		for i := range t.NumField() {
			f := t.Field(i)
			name := f.Tag.Get("toml")
			if name == "" {
				continue
			}
			if !slices.Contains(secretFields, name) {
				fields[name] = true
			}
			ft := f.Type
			if ft.Kind() == reflect.Slice {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				walk(ft)
			}
		}
	}
	walk(t)
	return fields
}

// Разборщик сообщает destination has type slice, но не называет ошибку [tenant].
func tenantTableHint(src []byte, err error) error {
	var table map[string]any
	if _, decodeErr := toml.Decode(string(src), &table); decodeErr != nil {
		return err
	}
	if _, isTable := table["tenant"].(map[string]any); isTable {
		return fmt.Errorf("нужен [[tenant]], а не [tenant]: %w", err)
	}
	return err
}
