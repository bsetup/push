package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
)

// Секрет арендатора из файла — под Docker secrets: значение переменной
// окружения видно в docker inspect, а файл секрета — нет. Так задаются ключ
// подписи (key_file, FR-58, ADR-0069) и секрет публикации
// (publish_secret_file, ADR-0075). Путь задают файлы конфигурации и
// переменная BSPUSH_TENANT_<ID>_…_FILE, поэтому файл читается после
// окружения — и при загрузке, а не первым запросом: нечитаемый файл — отказ
// старта, а не отказ каждого запроса портала. Путь остаётся в Tenant, секрет
// ложится рядом и дальше ничем не отличается от записанного значением.

// maxKeyFileBytes — предел файла секрета. Ключ портала — строка в сотню-другую
// байт (у bitrix-env — 128 знаков), а файл, по ошибке указавший на журнал
// или образ диска, читался бы в память целиком.
const maxKeyFileBytes = 64 << 10

// secretKind — секрет арендатора, который задают значением или файлом.
// Правила чтения файла у ключа подписи и секрета публикации одни, а имена
// ключей, правила значения и тексты отказа — свои.
type secretKind struct {
	field, fileField string
	// what — что лежит в файле («ключ подписи»), absent — чего в нём нет
	// («ключа»), short — кто задаёт одно из двух («ключ»), file — чем
	// является файл («файл ключа»).
	what, absent, short, file string
	// check — правила значения, harm — последствие негодного значения в
	// тексте отказа, adr — запись, на которую отказ ссылается.
	check     func(string) error
	harm, adr string
	// slot — значение и путь у арендатора.
	slot func(t *Tenant) (value, file *string)
	// forbidden — секрет арендатору t в режиме cloudMode не положен: файл не
	// читается, а отказ о самом поле даёт правило режима (CheckPublishAuth) —
	// один, с настоящей причиной. nil — положен всегда.
	forbidden func(cloudMode bool, t Tenant) bool
}

var (
	signingKeyKind = secretKind{
		field: "key", fileField: "key_file",
		what: "ключ подписи", absent: "ключа", short: "ключ", file: "файл ключа",
		check: CheckSigningKey, harm: " — арендатор не сможет проверить ни одной подписи", adr: "ADR-0069",
		slot: func(t *Tenant) (value, file *string) { return &t.Key, &t.KeyFile },
	}
	publishSecretKind = secretKind{
		field: "publish_secret", fileField: "publish_secret_file",
		what: "секрет публикации", absent: "секрета", short: "секрет", file: "файл секрета",
		check: CheckPublishSecret, adr: "ADR-0075",
		slot: func(t *Tenant) (value, file *string) { return &t.PublishSecret, &t.PublishSecretFile },
		forbidden: func(cloudMode bool, t Tenant) bool {
			return cloudMode || t.PublishAuth != PublishAuthBasic
		},
	}
	secretKinds = []secretKind{signingKeyKind, publishSecretKind}
)

// errWithoutFiles — файл секрета в содержимом, разобранном без файловой
// системы: читать секрет неоткуда, а арендатор без него отказал бы иначе —
// «ключ подписи пуст», по причине, которой в конфигурации нет.
func (k secretKind) errWithoutFiles() error {
	return fmt.Errorf("%s: %s читает только загрузка файла конфигурации, а разбор содержимого его не видит",
		k.fileField, k.file)
}

// errRelative — путь файла секрета не абсолютный. Значения отказ не
// показывает: на месте пути бывает сам секрет — переменная …_FILE, заданная
// вместо значения, — и отказ унёс бы его в stderr, а через ExecStartPre — в
// journald (NFR-22). Абсолютный путь отказы чтения файла цитируют: без него
// файл не найти.
func (k secretKind) errRelative() error {
	return fmt.Errorf("%s: путь не абсолютный (значение не показано — это может быть сам %s, а ему место в %s); "+
		"относительный путь было бы не от чего отсчитывать — задайте полный, например /run/secrets/<имя> (%s)",
		k.fileField, k.short, k.field, k.adr)
}

// readSecretFiles кладёт арендаторам секреты из файлов — ключ из key_file,
// секрет публикации из publish_secret_file — и возвращает нарушения:
// валидатор печатает их тем же списком, что и свои. fsys — файловая система
// загрузки, путь отсчитывается от её корня; nil — разбор без файлов (Parse).
// Значение из файла проверяется здесь же, правилами своего секрета, а
// валидатор его пропускает: отказ называет файл, а не ключ значения, которого
// в конфигурации нет. Секрет, который арендатору в режиме процесса не положен
// (forbidden), не читается: отказ о нём один — правила режима.
func readSecretFiles(cfg *Config, fsys fs.FS) []string {
	var problems []string
	for i := range cfg.TenantList {
		t := &cfg.TenantList[i]
		for _, kind := range secretKinds {
			value, file := kind.slot(t)
			if *file == "" || kind.forbidden != nil && kind.forbidden(cfg.Server.CloudMode, *t) {
				continue
			}
			secret, err := kind.fromFile(*t, *value, *file, fsys)
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s: %v", tenantRef(*t), err))
				continue
			}
			*value = secret
		}
	}
	return problems
}

// fromFile — секрет арендатора t из файла file. Значение и файл вместе —
// отказ, откуда бы ни пришло каждое: из файла или из окружения. Иначе
// действующий секрет зависел бы от правила старшинства, и портал с не тем
// ключом получал бы 4010 на каждую подпись. Относительный путь — отказ: его
// было бы не от чего отсчитывать — от основного файла, от файла арендаторов
// или от рабочего каталога, если путь задан переменной.
func (k secretKind) fromFile(t Tenant, value, file string, fsys fs.FS) (string, error) {
	switch {
	case value != "":
		return "", fmt.Errorf("%s и %s заданы вместе — %s задаёт одно из двух%s (%s)",
			k.field, k.fileField, k.short, k.clearHint(t), k.adr)
	case fsys == nil:
		return "", k.errWithoutFiles()
	case !path.IsAbs(file):
		return "", k.errRelative()
	}
	secret, err := k.read(fsys, file)
	if err != nil {
		return "", fmt.Errorf("%s = %q: %w", k.fileField, file, err)
	}
	if err = k.check(secret); err != nil {
		return "", fmt.Errorf("%s = %q: %w%s", k.fileField, file, err, k.harm)
	}
	return secret, nil
}

// clearHint — как убрать одно из двух значений: откуда пришло каждое, по
// итогу не видно, поэтому подсказка называет оба пути — правку файла или
// окружения и пустую переменную, которая снимает значение файла, не трогая
// его. Арендатору без годного id переменных нет — остаётся файл.
func (k secretKind) clearHint(t Tenant) string {
	if !envAddressable(t.ID) {
		return ""
	}
	return fmt.Sprintf("; лишнее уберите из файла или из окружения, а значение файла, не правя его, снимает "+
		"переменная с пустым значением — %s= или %s=", tenantEnvName(t.ID, k.field), tenantEnvName(t.ID, k.fileField))
}

// read читает секрет из файла file — абсолютного пути от корня fsys.
// Срезается один концевой перевод строки, \n или \r\n: его дописывают echo,
// редакторы и тот, кто создаёт секрет Docker из файла. Перевод строки или \r,
// оставшийся после него, — отказ: секрет пишется одной строкой, и вторая
// строка или \r от редактора дали бы значение, не совпадающее со значением
// портала. Прочие байты — секрет как есть: пробелы по краям ключа портала
// обрезать нельзя (CheckSigningKey). Сначала Stat, затем открытие: открытие
// FIFO на чтение ждало бы писателя без срока. Текст отказа содержимого файла
// не цитирует (NFR-22).
func (k secretKind) read(fsys fs.FS, file string) (string, error) {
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
		return "", fmt.Errorf("это каталог, а не %s", k.file)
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
		return "", fmt.Errorf("файл больше %d байт — это не %s", maxKeyFileBytes, k.what)
	}
	secret := trimLineEnd(string(data))
	switch {
	case secret == "":
		return "", fmt.Errorf("%s в файле нет: файл пуст или в нём только перевод строки", k.absent)
	case strings.ContainsAny(secret, "\r\n"):
		return "", fmt.Errorf(`в файле больше одной строки или символ \r — %s записывается одной строкой`, k.what)
	}
	return secret, nil
}

// trimLineEnd срезает один концевой перевод строки: \r\n или \n.
func trimLineEnd(s string) string {
	if trimmed, ok := strings.CutSuffix(s, "\r\n"); ok {
		return trimmed
	}
	return strings.TrimSuffix(s, "\n")
}
