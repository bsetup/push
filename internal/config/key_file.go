package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
)

const maxKeyFileBytes = 64 << 10

type secretKind struct {
	field, fileField string
	// what, absent, short и file — формы названия секрета для разных сообщений.
	what, absent, short, file string

	check     func(string) error
	harm, adr string

	slot func(t *Tenant) (value, file *string)
	// nil означает отсутствие запрета; запрещённый секрет не читается.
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

func (k secretKind) errWithoutFiles() error {
	return fmt.Errorf("%s: %s читает только загрузка файла конфигурации, а разбор содержимого его не видит",
		k.fileField, k.file)
}

func (k secretKind) errRelative() error {
	return fmt.Errorf("%s: путь не абсолютный (значение не показано — это может быть сам %s, а ему место в %s); "+
		"относительный путь было бы не от чего отсчитывать — задайте полный, например /run/secrets/<имя> (%s)",
		k.fileField, k.short, k.field, k.adr)
}

// Секрет из файла проверяется здесь, чтобы отказ назвал файл, а не ключ значения.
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

func (k secretKind) clearHint(t Tenant) string {
	if !envAddressable(t.ID) {
		return ""
	}
	return fmt.Sprintf("; лишнее уберите из файла или из окружения, а значение файла, не правя его, снимает "+
		"переменная с пустым значением — %s= или %s=", tenantEnvName(t.ID, k.field), tenantEnvName(t.ID, k.fileField))
}

// Stat до открытия защищает от бессрочного ожидания писателя FIFO.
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
	// Файл мог вырасти после Stat, поэтому ограничиваем чтение.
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

func trimLineEnd(s string) string {
	if trimmed, ok := strings.CutSuffix(s, "\r\n"); ok {
		return trimmed
	}
	return strings.TrimSuffix(s, "\n")
}
