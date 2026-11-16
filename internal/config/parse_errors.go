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

// Отказы разбора TOML. Разборщик цитирует то, чего не разобрал: ключ подписи
// без кавычек — «expected value but found "<начало ключа>" instead», длинное
// число — «… is out of range for int64», а незакрытая многострочная строка
// `"""` с неверной escape-последовательностью — весь хвост файла от `"""`,
// с ключами арендаторов и паролями строк подключения. Ключи лежат в файлах
// конфигурации, а текст отказа уходит в журнал юнита и в вывод config:
// секрета в нём быть не должно (NFR-22). Поэтому текст разборщика остаётся
// только там, где он заведомо не цитирует секрета, — список разрешённого, а
// не запрещённого: опечатку в имени ключа (KEY, kye) запретный список
// пропустил бы.

// secretFields — ключи схемы, значение которых — секрет или содержит его:
// ключ подписи арендатора, секрет публикации (пароль Basic, ADR-0075),
// диагностический ключ и строки подключения с паролем. key_file и
// publish_secret_file — пути, но на их место по ошибке вписывают сам секрет:
// ключ подписи портала у tenant[].key_file, содержимое PEM у
// listener[].tls.key_file, пароль у tenant[].publish_secret_file.
var secretFields = []string{"key", "key_file", "publish_secret", "publish_secret_file", "test_key", "dsn"}

// plainFields — имена ключей и таблиц схемы, кроме секретных: теги toml
// Config. Отказ о значении такого ключа текст разборщика сохраняет. Набор
// выводится из тегов — reflect здесь затем, чтобы новый ключ схемы не
// требовал второй записи.
var plainFields = schemaFields(reflect.TypeFor[Config]())

// secretAssignment — присваивание секретному ключу на строке файла: отказ на
// такой строке цитирует её, какой бы ключ разборщик ни назвал последним.
// Длинные имена — первыми: в отказе называется ключ строки целиком.
var secretAssignment = regexp.MustCompile(
	`(?:^|[\s{,.])["']?(publish_secret_file|publish_secret|key_file|key|test_key|dsn)["']?\s*=`)

// parseError оборачивает отказ разбора TOML файла src. Текст разборщика
// остаётся, только если отказ — о значении известного несекретного ключа (или
// о первой записи файла, где ключа ещё нет), в пути ключа нет секретного
// элемента, отказ не о escape-последовательности, не цитирует нескольких
// строк и стоит не на строке с секретным ключом, — или если это отказ о
// повторном ключе («Key '…' has already been defined»): значения он не
// цитирует. Иначе остаются строка, столбец и ключ. Отказ типа значения
// («incompatible types …») значения не цитирует и остаётся как есть.
func parseError(src []byte, err error) error {
	var pe toml.ParseError
	if !errors.As(err, &pe) {
		return fmt.Errorf("разбор TOML: %w", err)
	}
	// Копия без исходного текста: ParseError хранит файл целиком, и
	// ErrorWithPosition напечатал бы его строки, секретные тоже.
	bare := toml.ParseError{Message: pe.Message, Usage: pe.Usage, Position: pe.Position, LastKey: pe.LastKey}
	secret := secretAssignment.FindStringSubmatch(sourceLine(src, pe.Position.Line))
	// Отказ о \x, \u, \U цитирует строку от её начала, сколько бы она ни
	// тянулась, — с тем, что проглотила незакрытая """, и на одной строке
	// тоже: во встроенной таблице за ней идёт 'key' = "…".
	escape := strings.Contains(pe.Message, "hexadecimal digits after")
	// '\n' — один знак, который цитирует отказ заголовка или имени ключа, а
	// не проглоченная строка.
	multiline := strings.Contains(pe.Message, "\n") ||
		strings.Contains(strings.ReplaceAll(pe.Message, `'\n'`, ""), `\n`) || strings.Contains(pe.Message, `"""`)
	secretPath := slices.ContainsFunc(strings.Split(pe.LastKey, "."), func(e string) bool {
		return slices.Contains(secretFields, strings.Trim(e, `"'`))
	})
	// Пустой LastKey — отказ первой записи файла: заголовка или имени ключа,
	// он цитирует один знак.
	plain := pe.LastKey == "" || plainFields[lastElement(pe.LastKey)]
	if strings.HasPrefix(pe.Message, "Key '") || plain && !secretPath && !escape && !multiline && secret == nil {
		return fmt.Errorf("разбор TOML: %w", bare)
	}

	// Ключ — тот, чьё значение не разобрано (LastKey). Только отказ после
	// разобранного значения на строке с секретом называет ключ строки:
	// разборщик тогда последним называет таблицу.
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

// lastElement — последний элемент пути ключа, как его называет разборщик.
func lastElement(path string) string {
	return strings.Trim(path[strings.LastIndex(path, ".")+1:], `"'`)
}

// sourceLine — строка n файла src, считая с единицы; нет такой — пусто.
func sourceLine(src []byte, n int) string {
	lines := strings.Split(string(src), "\n")
	if n < 1 || n > len(lines) {
		return ""
	}
	return lines[n-1]
}

// schemaFields собирает имена тегов toml типа t и вложенных в него таблиц и
// массивов таблиц, кроме секретных.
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

// tenantTableHint дополняет отказ разбора файла, который объявляет
// арендаторов, — основного или файла арендаторов — подсказкой, если tenant в
// нём таблица, а не массив таблиц: [tenant] вместо [[tenant]] или одиночный
// [tenant.limits]. Текст разборщика об этом — «incompatible types …
// destination has type slice» — ошибку записи не называет. Фрагменту
// подсказка не даётся: [[tenant]] в нём не допускается вовсе.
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
