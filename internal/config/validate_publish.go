package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// demoClientID — md5("BITRIXDEMOLICENCE") (ADR-0076).
const demoClientID = "9300e3d70f5eb313b91e90b11fe0bdea"

const minPublishSecretBytes = 32

var (
	publishSecretGrammar = regexp.MustCompile(`^[A-Za-z0-9._~-]*$`)

	basicIDGrammar = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	// Нелатинский ID кодируется процентами и не служит префиксом (ADR-0078).
	prefixIDGrammar = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

	cloudClientIDGrammar = regexp.MustCompile(`^[a-f0-9]{32}$`)
)

func CheckPublishSecret(secret string) error {
	switch {
	case secret == "":
		return errors.New("секрет публикации пуст")
	case !publishSecretGrammar.MatchString(secret):
		return errors.New("в секрете публикации допустимы латинские буквы, цифры, «.», «_», «~» и «-»: их " +
			"rawurlencode портала оставляет как есть, и пароль в заголовке Basic совпадает с паролем в адресе")
	case len(secret) < minPublishSecretBytes:
		return fmt.Errorf("секрет публикации короче %d байт: его подбор открыл бы публикацию — задайте "+
			"случайный, например openssl rand -hex 32", minPublishSecretBytes)
	}
	return nil
}

// CheckPublishAuth принимает полный союз арендаторов, включая отключённых.
func CheckPublishAuth(cloudMode bool, testKey string, tenants []Tenant) error {
	problems := publishProblems(cloudMode, testKey, tenants)
	if len(problems) == 0 {
		return nil
	}
	return errors.New(strings.Join(problems, "\n"))
}

func publishProblems(cloudMode bool, testKey string, tenants []Tenant) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if cloudMode {
		checkCloudTenants(add, tenants)
	} else {
		checkNormalTenants(add, testKey, tenants)
	}
	return problems
}

func checkNormalTenants(add reporter, testKey string, tenants []Tenant) {
	for _, t := range tenants {
		ref := tenantRef(t)
		switch {
		case t.PublishAuth == "" && len(tenants) > 1:
			add("%s: publish_auth не объявлен — при двух и более арендаторах способ защиты публикации объявляется "+
				"у каждого: \"network\" — публикацию защищает сеть, \"basic\" — портал предъявляет логин id и пароль "+
				"publish_secret (FR-62, ADR-0075)", ref)
		case t.PublishAuth != "" && !oneOf(t.PublishAuth, PublishAuths):
			add("%s: publish_auth = %q — допустимы %s (ADR-0075)", ref, t.PublishAuth, strings.Join(PublishAuths, ", "))
		}
		if t.PublishAuth != PublishAuthBasic {
			if field := secretField(t); field != "" {
				add("%s: %s задан без publish_auth = \"basic\" — секрет публикации проверяется только у "+
					"basic-арендатора (ADR-0075)", ref, field)
			}
			continue
		}
		// Пустой и негодный id отвергает своё правило (CheckTenantID).
		if CheckTenantID(t.ID) == nil && !basicIDGrammar.MatchString(t.ID) {
			add("%s: при publish_auth = \"basic\" id — логин Basic: допустимы латинские буквы, цифры, «.», «_» "+
				"и «-» (ADR-0075)", ref)
		}
		switch {
		case t.PublishSecretFile != "":
			// Секрет из файла уже проверен при загрузке, отказ называет файл.
		case t.PublishSecret == "":
			add("%s: publish_auth = \"basic\" без секрета публикации — задайте publish_secret или "+
				"publish_secret_file: без секрета публикацию арендатора не пройдёт никто (ADR-0075)", ref)
		default:
			if err := CheckPublishSecret(t.PublishSecret); err != nil {
				add("%s: publish_secret: %v (ADR-0075)", ref, err)
			}
		}
	}
	checkSecretsApart(add, testKey, tenants)
}

func secretField(t Tenant) string {
	switch {
	case t.PublishSecretFile != "":
		return "publish_secret_file"
	case t.PublishSecret != "":
		return "publish_secret"
	}
	return ""
}

func checkSecretsApart(add reporter, testKey string, tenants []Tenant) {
	for i, t := range tenants {
		if t.PublishAuth != PublishAuthBasic || t.PublishSecret == "" {
			continue
		}
		ref := tenantRef(t)
		for _, other := range tenants {
			if other.Key != "" && other.Key == t.PublishSecret {
				add("%s: секрет публикации совпадает с ключом подписи, которым владеет %s, — секрет живёт в "+
					"адресе публикации портала, и его утечка отдала бы ключ, которым подписаны каналы (ADR-0075)",
					ref, tenantRef(other))
			}
		}
		if testKey != "" && testKey == t.PublishSecret {
			add("%s: секрет публикации совпадает с security.test_key — диагностическим ключом подписываются "+
				"каналы всех арендаторов (ADR-0075, ADR-0028)", ref)
		}
		for _, other := range tenants[i+1:] {
			if other.PublishAuth == PublishAuthBasic && other.PublishSecret == t.PublishSecret {
				add("%s и %s: секреты публикации совпадают — каждый портал публиковал бы и под логином соседа "+
					"(ADR-0075)", ref, tenantRef(other))
			}
		}
	}
}

func checkCloudTenants(add reporter, tenants []Tenant) {
	keyOwner := map[string]Tenant{}
	for _, t := range tenants {
		ref := tenantRef(t)
		if t.PublishAuth != "" {
			add("%s: publish_auth в облачном режиме не задаётся — публикацию каждого арендатора проверяет "+
				"подпись signature= (ADR-0076)", ref)
		}
		if field := secretField(t); field != "" {
			add("%s: %s в облачном режиме не задаётся — публикацию проверяет подпись, секрета публикации нет "+
				"(ADR-0076)", ref, field)
		}
		if CheckTenantID(t.ID) == nil && !prefixIDGrammar.MatchString(t.ID) {
			add("%s: в облачном режиме id — префикс пути shared_server_address: допустимы латинские буквы, цифры, "+
				"«.», «_» и «-», первым — буква или цифра (ADR-0076, ADR-0078)", ref)
		}
		checkCloudClientID(add, ref, t.ClientID)
		if IsShortSigningKey(t.Key) {
			add("%s: ключ подписи короче %d байт — в облачном режиме он подписывает и публикацию, и его подбор "+
				"открыл бы её (ADR-0076, ADR-0060)", ref, MinKeyBytes)
		}
		if CheckSigningKey(t.Key) != nil {
			continue // негодный ключ отвергнут своим правилом
		}
		if first, dup := keyOwner[t.Key]; dup {
			add("%s и %s: одинаковый ключ подписи — в облачном режиме ключ подписывает публикацию, и портал "+
				"публиковал бы от имени соседа (ADR-0076)", tenantRef(first), ref)
			continue
		}
		keyOwner[t.Key] = t
	}
}

func checkCloudClientID(add reporter, ref, clientID string) {
	switch {
	case clientID == "":
		add("%s: client_id не задан — в облачном режиме он обязателен: портал называет себя хешем лицензии "+
			"md5(\"BITRIX\" . <ключ лицензии> . \"LICENCE\") (ADR-0076)", ref)
	case !cloudClientIDGrammar.MatchString(clientID):
		add("%s: client_id = %q — в облачном режиме это хеш лицензии: 32 знака 0-9a-f (ADR-0076)", ref, clientID)
	case clientID == demoClientID:
		add("%s: client_id — хеш ключа лицензии DEMO (%s), общий для всех DEMO-установок: облачному арендатору "+
			"он запрещён — портал с ключом DEMO подключают в обычном режиме (ADR-0076)", ref, demoClientID)
	}
}
