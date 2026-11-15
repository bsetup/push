package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
)

// Ключ арендатора из файла (FR-58, ADR-0069) — под Docker secrets: значение
// переменной окружения видно в docker inspect, а файл секрета — нет. Путь
// задают файлы конфигурации и переменная BSPUSH_TENANT_<ID>_KEY_FILE, поэтому
// файл читается после окружения — и при загрузке, а не первой подписью:
// нечитаемый файл — отказ старта, а не отказ каждого запроса портала.
// Путь остаётся в Tenant.KeyFile, ключ ложится в Tenant.Key и дальше
// ничем не отличается от ключа, записанного в key.

// maxKeyFileBytes — предел файла ключа. Ключ портала — строка в сотню-другую
// байт (у bitrix-env — 128 знаков), а key_file, по ошибке указавший на журнал
// или образ диска, читался бы в память целиком.
const maxKeyFileBytes = 64 << 10

// errKeyFileWithoutFiles — key_file в содержимом, разобранном без файловой
// системы: читать ключ неоткуда, а арендатор без ключа отказал бы иначе —
// «ключ подписи пуст», по причине, которой в конфигурации нет.
var errKeyFileWithoutFiles = errors.New(
	"key_file: файл ключа читает только загрузка файла конфигурации, а разбор содержимого его не видит")

// errRelativeKeyFile — key_file не абсолютным путём. Значения отказ не
// показывает: на месте пути бывает сам ключ — BSPUSH_TENANT_<ID>_KEY_FILE,
// заданная вместо …_KEY, — и отказ унёс бы его в stderr, а через
// ExecStartPre — в journald (NFR-22). Абсолютный путь отказы чтения файла
// цитируют: без него файл не найти.
var errRelativeKeyFile = errors.New("key_file: путь не абсолютный (значение не показано — это может быть сам " +
	"ключ, а ему место в key); относительный путь было бы не от чего отсчитывать — задайте полный, " +
	"например /run/secrets/<имя> (ADR-0069)")

// readKeyFiles кладёт в Key арендаторов с key_file ключ из файла и
// возвращает нарушения: валидатор печатает их тем же списком, что и свои.
// fsys — файловая система загрузки, путь key_file отсчитывается от её корня;
// nil — разбор без файлов (Parse). Ключ арендатора с key_file проверяется
// здесь же, правилами ключа подписи, а валидатор его пропускает: отказ
// называет файл, а не key, которого в конфигурации нет.
func readKeyFiles(cfg *Config, fsys fs.FS) []string {
	var problems []string
	for i := range cfg.TenantList {
		t := &cfg.TenantList[i]
		if t.KeyFile == "" {
			continue
		}
		key, err := keyFromFile(*t, fsys)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", tenantRef(*t), err))
			continue
		}
		t.Key = key
	}
	return problems
}

// keyFromFile — ключ арендатора t из его key_file. key и key_file вместе —
// отказ, откуда бы ни пришло каждое: из файла или из окружения. Иначе
// действующий ключ зависел бы от правила старшинства между двумя ключами, и
// портал с неверным ключом получал бы 4010 на каждую подпись. Относительный
// путь — отказ: его было бы не от чего отсчитывать — от основного файла, от
// файла арендаторов или от рабочего каталога, если путь задан переменной.
func keyFromFile(t Tenant, fsys fs.FS) (string, error) {
	switch {
	case t.Key != "":
		return "", fmt.Errorf("key и key_file заданы вместе — ключ задаёт одно из двух%s (ADR-0069)", clearKeyHint(t))
	case fsys == nil:
		return "", errKeyFileWithoutFiles
	case !path.IsAbs(t.KeyFile):
		return "", errRelativeKeyFile
	}
	key, err := readKey(fsys, t.KeyFile)
	if err != nil {
		return "", fmt.Errorf("key_file = %q: %w", t.KeyFile, err)
	}
	if err = CheckSigningKey(key); err != nil {
		return "", fmt.Errorf("key_file = %q: %w — арендатор не сможет проверить ни одной подписи", t.KeyFile, err)
	}
	return key, nil
}

// clearKeyHint — как убрать одно из двух значений: откуда пришло каждое, по
// итогу не видно, поэтому подсказка называет оба пути — правку файла или
// окружения и пустую переменную, которая снимает значение файла, не трогая
// его. Арендатору без годного id переменных нет — остаётся файл.
func clearKeyHint(t Tenant) string {
	if !envAddressable(t.ID) {
		return ""
	}
	return fmt.Sprintf("; лишнее уберите из файла или из окружения, а значение файла, не правя его, снимает "+
		"переменная с пустым значением — %s= или %s=", tenantEnvName(t.ID, "key"), tenantEnvName(t.ID, "key_file"))
}

// readKey читает ключ из файла file — абсолютного пути от корня fsys.
// Срезается один концевой перевод строки, \n или \r\n: его дописывают echo,
// редакторы и тот, кто создаёт секрет Docker из файла. Перевод строки или \r,
// оставшийся после него, — отказ: ключ подписи пишется одной строкой, и
// вторая строка или \r от редактора дали бы ключ, не совпадающий с ключом
// портала, — 4010 на каждую подпись. Прочие байты — ключ как есть: пробелы
// по краям ключа портала обрезать нельзя (CheckSigningKey). Сначала Stat,
// затем открытие: открытие FIFO на чтение ждало бы писателя без срока. Текст
// отказа содержимого файла не цитирует (NFR-22).
func readKey(fsys fs.FS, file string) (string, error) {
	name := strings.TrimPrefix(path.Clean(file), "/")
	if name == "" {
		name = "."
	}
	info, err := fs.Stat(fsys, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", errors.New("файла нет")
	case err != nil:
		return "", fmt.Errorf("файл не читается: %w", pathCause(err))
	case info.IsDir():
		return "", errors.New("это каталог, а не файл ключа")
	case !info.Mode().IsRegular():
		return "", errors.New("не обычный файл")
	}
	f, err := fsys.Open(name)
	if err != nil {
		return "", fmt.Errorf("файл не читается: %w", pathCause(err))
	}
	defer func() { _ = f.Close() }()
	// Предел — при чтении, а не по размеру из Stat: файл мог вырасти после
	// него.
	data, err := io.ReadAll(io.LimitReader(f, maxKeyFileBytes+1))
	switch {
	case err != nil:
		return "", fmt.Errorf("файл не читается: %w", pathCause(err))
	case len(data) > maxKeyFileBytes:
		return "", fmt.Errorf("файл больше %d байт — это не ключ подписи", maxKeyFileBytes)
	}
	key := trimLineEnd(string(data))
	switch {
	case key == "":
		return "", errors.New("ключа в файле нет: файл пуст или в нём только перевод строки")
	case strings.ContainsAny(key, "\r\n"):
		return "", errors.New(`в файле больше одной строки или символ \r — ключ подписи записывается одной строкой`)
	}
	return key, nil
}

// trimLineEnd срезает один концевой перевод строки: \r\n или \n.
func trimLineEnd(s string) string {
	if trimmed, ok := strings.CutSuffix(s, "\r\n"); ok {
		return trimmed
	}
	return strings.TrimSuffix(s, "\n")
}
