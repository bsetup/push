package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Проверки ключей подписи и арендаторов. Правила для ключа и идентификатора
// экспортированы: реестр арендаторов применяет их к союзу всех источников,
// в том числе к строкам таблицы БД, которых валидатор не видит (FR-41, FR-43).

// keyPlaceholder — начало плейсхолдера ключа в шаблонах. Сервер, поднятый с
// ключом из шаблона, работает с общеизвестным ключом — это тот самый
// молчаливый отказ, против которого написан ADR-0006.
const keyPlaceholder = "CHANGE-ME"

// CheckSigningKey отвечает, годится ли строка ключом подписи: пустая — не
// задана, из одних пробелов — почти наверняка обрезанная подстановка, а
// CHANGE-ME… — плейсхолдер из шаблона (ADR-0006, П8-10). Байты ключа в
// остальном берутся как есть: пробелы по краям ключа портала обрезать нельзя,
// подпись на стороне PHP их учитывает.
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

// MaxTenantIDLength — предел длины идентификатора арендатора в символах.
// Идентификатор входит в первичные ключи таблиц, а колонка у MySQL —
// VARCHAR(190): длиннее неё каждая запись арендатора отказывала бы (П5-14).
// Предел взят с запасом.
const MaxTenantIDLength = 64

var tenantIDGrammar = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N}._-]*$`)

// CheckTenantID отвечает, годится ли строка идентификатором арендатора: буквы,
// цифры, «.», «_» и «-», первым — буква или цифра, не длиннее
// MaxTenantIDLength символов. Идентификатор становится частью ключей Redis,
// первичных ключей таблиц, метки метрик и строки журнала, и пробел, перевод
// строки или разделитель в нём там неуместны (FR-43).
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
	switch {
	case c.Security.Key == "" && len(c.TenantList) == 0:
		add(
			"не задан ни security.key, ни один [[tenant]]: работоспособная конфигурация без ключа подписи невозможна (NFR-18, ADR-0006)",
		)
	case c.Security.Key != "":
		if err := CheckSigningKey(c.Security.Key); err != nil {
			add("security.key: %v (ADR-0006)", err)
		}
	}
	// Диагностический ключ необязателен, но заданный подписывает каналы любого
	// арендатора (ADR-0028), и правило у него то же, что у ключа подписи:
	// пробелы — обрезанная подстановка, CHANGE-ME… — плейсхолдер (Ф-М3). Сверх
	// того — длина: его задаёт сам эксплуатант, не портал, и короткий ключ,
	// подбираемый онлайн, открывал бы каналы всех арендаторов (ADR-0060).
	if c.Security.TestKey != "" {
		if err := CheckSigningKey(c.Security.TestKey); err != nil {
			add("security.test_key: %v (ADR-0028)", err)
		} else if len(c.Security.TestKey) < MinKeyBytes {
			add("security.test_key короче %d байт: им подписываются каналы любого арендатора, и короткий ключ "+
				"подбирается — задайте случайный ключ не короче %d байт или оставьте пустым (ADR-0060)", MinKeyBytes, MinKeyBytes)
		}
	}
}

// MinKeyBytes — длина ключа подписи в байтах, ниже которой ключ считается
// слабым (ADR-0060): у security.test_key — отказ при старте, у ключа портала
// (security.key, [[tenant]].key) — предупреждение. 32 байта — длина вывода
// SHA-256 и ключа openssl rand -hex 16; ключ bitrix-env — 128 символов.
const MinKeyBytes = 32

// IsShortSigningKey — ключ принят правилами ADR-0006, но короче MinKeyBytes:
// о нём предупреждают, а не отказывают (ADR-0060). Отвергнутый ключ (пустой,
// пробелы, плейсхолдер) о длине не предупреждает — о нём уже сказано другое.
// Правило одно на ключи файла (предупреждения конфигурации) и на ключи таблицы
// арендаторов (предупреждение источника tenant.SQLSource).
func IsShortSigningKey(key string) bool {
	return CheckSigningKey(key) == nil && len(key) < MinKeyBytes
}

func (c Config) checkTenants(add reporter) {
	seenID := map[string]bool{}
	seenHost := map[string]string{}
	hostOwner := map[string]string{}
	seenClientID := map[string]string{}
	enabled := 0
	for i, t := range c.TenantList {
		where := fmt.Sprintf("tenant[%d]", i)
		if err := CheckTenantID(t.ID); err != nil {
			add("%s: id = %q: %v (FR-43)", where, t.ID, err)
		}
		if t.Key == "" {
			// Пресет cluster ключей арендаторов не хранит вовсе — их задаёт
			// окружение (ADR-0006, П8-12), и отказ называет переменную.
			add("%s (id = %q): key: ключ подписи пуст — задайте key в файле или переменную %s: "+
				"без ключа арендатор не сможет проверить ни одной подписи",
				where, t.ID, envName(fmt.Sprintf("tenant_%d", i), "key"))
		} else if err := CheckSigningKey(t.Key); err != nil {
			add("%s (id = %q): key: %v — арендатор не сможет проверить ни одной подписи", where, t.ID, err)
		}
		if t.Algo != "" && !oneOf(t.Algo, SignAlgos) {
			add("%s: algo = %q — допустимы %s", where, t.Algo, strings.Join(SignAlgos, ", "))
		}
		if t.ID != "" && seenID[t.ID] {
			add("два арендатора с одинаковым id = %q: нарушает изоляцию по tenant_id (FR-43)", t.ID)
		}
		seenID[t.ID] = true
		if t.Enabled {
			enabled++
		}

		for _, h := range t.Hosts {
			if strings.TrimSpace(h) == "" {
				add("%s (id = %q): пустая запись в hosts — ни один запрос под неё не подпадёт", where, t.ID)
				continue
			}
			// Хост сравнивается так же, как его разрешает реестр, — без учёта
			// регистра: имена доменов регистронезависимы (FR-41, П11-10).
			lower := strings.ToLower(h)
			if prev, dup := seenHost[lower]; dup {
				add(
					"хост %q у арендатора %q и хост %q у %q совпадают без учёта регистра: арендатор запроса не определяется однозначно (FR-41)",
					h,
					t.ID,
					prev,
					hostOwner[lower],
				)
			}
			seenHost[lower] = h
			hostOwner[lower] = t.ID
		}
		if t.ClientID != "" {
			if prev, dup := seenClientID[t.ClientID]; dup {
				add(
					"client_id %q объявлен и у арендатора %q, и у %q: арендатор запроса не определяется однозначно (FR-41)",
					t.ClientID,
					prev,
					t.ID,
				)
			}
			seenClientID[t.ClientID] = t.ID
		}
	}

	// Источник БД может добавить включённых арендаторов, а [[tenant]] из
	// одних выключенных при source = "config" — это процесс, отвечающий 4036
	// на каждый запрос.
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
