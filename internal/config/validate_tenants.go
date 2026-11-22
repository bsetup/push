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

// keyPlaceholder — начало плейсхолдера ключа в шаблонах. Процесс, поднятый с
// ключом из шаблона, работает с общеизвестным ключом: это молчаливый отказ,
// против которого написан ADR-0006.
const keyPlaceholder = "CHANGE-ME"

// CheckSigningKey отвечает, годится ли строка ключом подписи: пустая — не
// задана, из одних пробелов — почти наверняка обрезанная подстановка, а
// CHANGE-ME… — плейсхолдер из шаблона (ADR-0006). Байты ключа в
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
// VARCHAR(190): длиннее неё каждая запись арендатора отказывала бы.
// Предел взят с запасом.
const MaxTenantIDLength = 64

var tenantIDGrammar = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N}._-]*$`)

// CheckTenantID отвечает, годится ли строка идентификатором арендатора: буквы,
// цифры, «.», «_» и «-», первым — буква или цифра, не длиннее
// MaxTenantIDLength символов. Идентификатор становится частью ключей Redis,
// первичных ключей таблиц, метки метрик и строки журнала, и пробел, перевод
// строки или разделитель в нём там неуместны (FR-43). Фигурных скобок в нём
// нет и быть не должно: в ключе Redis арендатор — хеш-тег {<арендатор>}, и
// тег кончается на первой «}» (ADR-0082) — со скобкой в id ключи разных
// арендаторов могли бы совпасть.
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
	// Диагностический ключ необязателен, но заданный подписывает каналы любого
	// арендатора (ADR-0028), и правило у него то же, что у ключа подписи:
	// пробелы — обрезанная подстановка, CHANGE-ME… — плейсхолдер. Сверх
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
// ([[tenant]].key, sign_key таблицы арендаторов) — предупреждение. 32 байта —
// длина вывода SHA-256 и ключа openssl rand -hex 16; ключ bitrix-env — 128
// символов.
const MinKeyBytes = 32

// IsShortSigningKey — ключ принят правилами ADR-0006, но короче MinKeyBytes:
// о нём предупреждают, а не отказывают (ADR-0060). Отвергнутый ключ (пустой,
// пробелы, плейсхолдер) о длине не предупреждает — о нём уже сказано другое.
// Правило одно на ключи файла (предупреждения конфигурации) и на ключи таблицы
// арендаторов (предупреждение источника tenant.SQLSource).
func IsShortSigningKey(key string) bool {
	return CheckSigningKey(key) == nil && len(key) < MinKeyBytes
}

// tenantRef называет арендатора в сообщении — по id, как его называет
// оператор и как его адресует окружение (ADR-0066). Порядковый номер в
// сообщение не идёт: он сдвигается, когда арендатора добавляют или убирают,
// и указывал бы на соседа. Арендатор без id называется причиной. Арендатор
// файла арендаторов называется ещё и файлом (FR-56): таких файлов много, и
// без имени файла его пришлось бы искать по всем.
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

// tenantFilePrefix — начало сообщения об арендаторе файла арендаторов, у
// которого нечем назвать самого арендатора: имя файла.
func tenantFilePrefix(t Tenant) string {
	if t.origin.tenantFile {
		return t.origin.file + ": "
	}
	return ""
}

// sameIDOrigins — где объявлены два арендатора с одним id, если хотя бы
// один — из файла арендаторов: оба файла, основной тоже, или один, если оба
// в нём. Два арендатора основного файла называются, как всякий арендатор
// основного файла, только по id; у конфигурации из Parse файлов нет.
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
	// Арендаторы только явные (ADR-0067): без [[tenant]] при source = "config"
	// ключа подписи нет ни у кого, и процесс отвечал бы отказом на каждый
	// запрос. При source ∈ {sql, both} арендаторов даёт таблица, а пустое
	// объединение отвергает реестр при старте.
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
			// Ключ из файла проверил слой файлов (readSecretFiles): его отказ
			// называет файл, а не key, которого в конфигурации нет.
		case t.Key == "":
			// Пресеты ключей арендаторов не хранят: ключ задаёт окружение
			// (ADR-0006), и отказ называет переменные ключа и файла ключа
			// (ADR-0069). Арендатору без годного id переменных нет —
			// остаётся файл.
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
			// Хост сравнивается без учёта регистра, как его разрешает реестр:
			// имена доменов регистронезависимы (FR-41).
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

	// Правила режима публикации считают весь набор, отключённых тоже. При
	// source = "sql" арендаторы файла не действуют — союз с таблицей
	// проверяет реестр (ADR-0075).
	if c.Tenants.Source != TenantSourceSQL {
		for _, p := range publishProblems(c.Server.CloudMode, c.Security.TestKey, c.TenantList) {
			add("%s", p)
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
