package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const keyPlaceholder = "CHANGE-ME"

// Пробелы по краям ключа учитываются подписью PHP и не обрезаются.
func CheckSigningKey(key string) error {
	trimmed := strings.TrimSpace(key)
	switch {
	case key == "":
		return errors.New("ключ подписи пуст")
	case trimmed == "":
		return errors.New("ключ подписи состоит из одних пробелов")
	case strings.HasPrefix(strings.ToUpper(trimmed), keyPlaceholder):
		return fmt.Errorf("ключ подписи — плейсхолдер %s… из шаблона, а не ключ портала", keyPlaceholder)
	}
	return nil
}

const MaxTenantIDLength = 64

var tenantIDGrammar = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N}._-]*$`)

// Скобки в ID нарушили бы границу Redis hash-tag и изоляцию арендаторов (ADR-0082).
func CheckTenantID(id string) error {
	switch {
	case id == "":
		return errors.New("пустой id")
	case utf8.RuneCountInString(id) > MaxTenantIDLength:
		return fmt.Errorf("id длиннее %d символов", MaxTenantIDLength)
	case !tenantIDGrammar.MatchString(id):
		return errors.New("в id допустимы буквы, цифры, «.», «_» и «-», первым — буква или цифра")
	}
	return nil
}

func (c Config) checkSecurity(add reporter) {
	if c.Security.TestKey != "" {
		if err := CheckSigningKey(c.Security.TestKey); err != nil {
			add("security.test_key: %v (ADR-0028)", err)
		} else if len(c.Security.TestKey) < MinKeyBytes {
			add("security.test_key короче %d байт: им подписываются каналы любого арендатора, и короткий ключ "+
				"подбирается — задайте случайный ключ не короче %d байт или оставьте пустым (ADR-0060)", MinKeyBytes, MinKeyBytes)
		}
	}
}

const MinKeyBytes = 32

func IsShortSigningKey(key string) bool {
	return CheckSigningKey(key) == nil && len(key) < MinKeyBytes
}

// Индекс может сдвинуться и указать на другого арендатора.
func tenantRef(t Tenant) string {
	ref := "арендатор без id"
	if t.ID != "" {
		ref = fmt.Sprintf("арендатор %q", t.ID)
	}
	if t.origin.tenantFile {
		ref += " (" + t.origin.file + ")"
	}
	return ref
}

func tenantFilePrefix(t Tenant) string {
	if t.origin.tenantFile {
		return t.origin.file + ": "
	}
	return ""
}

func sameIDOrigins(first, second Tenant) string {
	switch a, b := first.Origin(), second.Origin(); {
	case !first.origin.tenantFile && !second.origin.tenantFile:
		return ""
	case a == b:
		return " в " + a
	default:
		return " — в " + a + " и в " + b
	}
}

func (c Config) checkTenants(add reporter) {
	if len(c.TenantList) == 0 && c.Tenants.Source == TenantSourceConfig {
		add("не задан ни один арендатор: объявите [[tenant]] с id и key в основном файле или в файле " +
			"арендаторов из [tenants] include (tenants.d/*.toml); key — ключ подписи портала " +
			"(pull.signature_key), его можно оставить пустым и задать переменной BSPUSH_TENANT_<ID>_KEY " +
			"(NFR-18, ADR-0067)")
	}

	seenID := map[string]Tenant{}
	seenHost := map[string]string{}
	hostOwner := map[string]string{}
	clientOwner := map[string]string{}
	enabled := 0
	for _, t := range c.TenantList {
		ref := tenantRef(t)
		if t.ID == "" {
			add("%sу арендатора не задан id — без него арендатора не различить ни в хранилище, ни в окружении (FR-43)",
				tenantFilePrefix(t))
		} else if err := CheckTenantID(t.ID); err != nil {
			add("%s: %v (FR-43)", ref, err)
		} else if err := CheckPrefixID(t.ID, c.Paths); err != nil {
			add("%s: %v", ref, err)
		}
		switch {
		case t.KeyFile != "":
			// Ключ файла уже проверен при загрузке, отказ называет файл.
		case t.Key == "":
			where := "задайте key или key_file в файле"
			if envAddressable(t.ID) {
				where += " или переменную " + tenantEnvName(t.ID, "key") + " либо " + tenantEnvName(t.ID, "key_file")
			}
			add("%s: key: ключ подписи пуст — %s: без ключа арендатор не сможет проверить ни одной подписи", ref, where)
		default:
			if err := CheckSigningKey(t.Key); err != nil {
				add("%s: key: %v — арендатор не сможет проверить ни одной подписи", ref, err)
			}
		}
		if t.Algo != "" && !oneOf(t.Algo, SignAlgos) {
			add("%s: algo = %q — допустимы %s", ref, t.Algo, strings.Join(SignAlgos, ", "))
		}
		if first, dup := seenID[t.ID]; t.ID != "" && dup {
			add("два арендатора с одинаковым id = %q%s: нарушает изоляцию по tenant_id (FR-43)",
				t.ID, sameIDOrigins(first, t))
		} else {
			seenID[t.ID] = t
		}
		if t.Enabled {
			enabled++
		}

		for _, h := range t.Hosts {
			if strings.TrimSpace(h) == "" {
				add("%s: пустая запись в hosts — ни один запрос под неё не подпадёт", ref)
				continue
			}
			lower := strings.ToLower(h)
			if prev, dup := seenHost[lower]; dup {
				add("хост %q (%s) и хост %q (%s) совпадают без учёта регистра: арендатор запроса не определяется "+
					"однозначно (FR-41)", prev, hostOwner[lower], h, ref)
			}
			seenHost[lower] = h
			hostOwner[lower] = ref
		}
		if t.ClientID != "" {
			if prev, dup := clientOwner[t.ClientID]; dup {
				add("client_id %q объявлен дважды — %s и %s: арендатор запроса не определяется однозначно (FR-41)",
					t.ClientID, prev, ref)
			}
			clientOwner[t.ClientID] = ref
		}
	}

	// При source=sql объединение источников проверяет реестр (ADR-0075).
	if c.Tenants.Source != TenantSourceSQL {
		for _, p := range publishProblems(c.Server.CloudMode, c.Security.TestKey, c.TenantList) {
			add("%s", p)
		}
	}

	if len(c.TenantList) > 0 && enabled == 0 && c.Tenants.Source == TenantSourceConfig {
		add("ни одного включённого арендатора: все [[tenant]] с enabled = false, а tenants.source = \"config\" — " +
			"каждый запрос получил бы 4036")
	}
	if c.Tenants.Source != TenantSourceConfig && c.Tenants.DSN == "" {
		add(
			"tenants.source = %q, но tenants.dsn пуст: источник арендаторов в БД включён, а подключаться некуда",
			c.Tenants.Source,
		)
	}
}
