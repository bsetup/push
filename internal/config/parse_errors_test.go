package config

import (
	"fmt"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hiddenDetail — отказ разбора без текста разборщика (NFR-22).
const hiddenDetail = ": запись не по правилам TOML — текст разборщика не показывается, в нём может быть секрет (NFR-22)"

// escapeHint — подсказка отказа о escape-последовательности: он же — отказ
// незакрытой строки """, проглотившей следующие.
const escapeHint = `; неверная escape-последовательность \x, \u или \U либо не закрыта """?`

// secretProbes — значения ключа подписи, которые разборщик TOML цитирует в
// отказе: ключ без кавычек («expected value but found …») и число вне int64
// («… is out of range»). secret — то, чего в отказе быть не должно.
var secretProbes = map[string]struct{ value, secret string }{
	"ключ без кавычек":    {"supersecretbarekey0123456789abcdef", "supersecretbarekey"},
	"число вне диапазона": {"12345678901234567890", "1234567890"},
}

// Отказ разбора значения ключа подписи не показывает значения ни в файле
// арендаторов, где ключи и лежат, ни в основном файле: текст отказа уходит в
// журнал юнита и в вывод config (NFR-22, ср. parse_errors.go). Остаются файл,
// строка, столбец и ключ, по ним значение находят.
func TestParseErrorOfSigningKeyDoesNotShowTheValue(t *testing.T) {
	for name, probe := range secretProbes {
		tenant := "[[tenant]]\nid = \"a\"\nkey=" + probe.value + "\n"
		for where, c := range map[string]struct {
			fsys           []string
			file, position string
		}{
			"файл арендаторов": {[]string{"config.toml", tenantsMain, "tenants.d/a.toml", tenant},
				tenantsDir + "a.toml", "строка 3, столбец 5"},
			"основной файл": {[]string{"config.toml", "[store]\ndsn = \"/tmp/s.db\"\n" + tenant},
				mainFile, "строка 5, столбец 5"},
		} {
			t.Run(name+", "+where, func(t *testing.T) {
				_, _, err := LoadFS(layout(c.fsys...), mainFile, noEnv, nil)

				require.Errorf(t, err, "неразбираемый ключ обязан отвергаться")
				assert.NotContainsf(t, err.Error(), probe.secret, "отказ не показывает значение ключа: %v", err)
				assert.Containsf(t, err.Error(), c.file+": разбор TOML: "+c.position+`, ключ "tenant.key"`+hiddenDetail+
					"; строку пишут в кавычках", "отказ называет файл, место, ключ и выход: %v", err)
			})
		}
	}
}

// Незакрытая многострочная строка `"""` несекретного ключа проглатывает
// следующие строки файла, и неверная escape-последовательность в них
// заставляет разборщик процитировать весь хвост, с ключами арендаторов,
// паролями строк подключения и диагностическим ключом. Отказ называет место и
// подсказывает незакрытую строку, хвоста не показывает.
func TestUnclosedMultilineStringDoesNotShowFollowingSecrets(t *testing.T) {
	tenants := "[[tenant]]\nid = \"a\"\nname = \"\"\"Portal\nkey = \"SECRETxyz0123456789abcdef0123456\"\n" +
		"[[tenant]]\nid = \"b\"\nname = \"C:\\%s\\b\"\n"
	for name, c := range map[string]struct {
		fsys          []string
		secret, where string
	}{
		"ключ арендатора, \\u": {[]string{"config.toml", tenantsMain, "tenants.d/a.toml", fmt.Sprintf(tenants, "users")},
			"SECRETxyz", tenantsDir + `a.toml: разбор TOML: строка 7, столбец 11, ключ "tenant.name"`},
		"ключ арендатора, \\U": {[]string{"config.toml", tenantsMain, "tenants.d/a.toml", fmt.Sprintf(tenants, "Users")},
			"SECRETxyz", tenantsDir + `a.toml: разбор TOML: строка 7, столбец 11, ключ "tenant.name"`},
		"пароль store.dsn": {[]string{"config.toml", "[server]\nmode = \"\"\"standalone\n[store]\n" +
			"dsn = \"postgres://u:PASS@h/db\"\n[log]\nfile = \"C:\\x\"\n"},
			"PASS", mainFile + `: разбор TOML: строка 6, столбец 11, ключ "server.mode"`},
		"security.test_key": {[]string{"config.toml", "[security]\nalgo = \"\"\"sha1\ntest_key = \"TESTSECRET\\U\"\n"},
			"TESTSECRET", mainFile + `: разбор TOML: строка 3, столбец 11, ключ "security.algo"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := LoadFS(layout(c.fsys...), mainFile, noEnv, nil)

			require.Errorf(t, err, "незакрытая строка обязана отвергаться")
			assert.NotContainsf(t, err.Error(), c.secret, "отказ не показывает проглоченных строк: %v", err)
			assert.Containsf(t, err.Error(), c.where+hiddenDetail+escapeHint,
				"отказ называет место и ключ незакрытой строки и подсказывает её: %v", err)
		})
	}
}

// Незакрытая """ во встроенной таблице на одной строке: отказ о escape
// цитирует хвост строки без перевода строки, а секретный ключ за ней записан
// в одинарных кавычках. Отказ о escape-последовательности текст разборщика
// не сохраняет: он цитирует строку любой длины.
func TestUnclosedStringInInlineTableDoesNotShowSecrets(t *testing.T) {
	for name, c := range map[string]struct{ src, key string }{
		"ключ арендатора": {"tenant = [{ id = \"a\", name = \"\"\"Portal, 'key' = \"SECRETxyz\", hosts = [\"\\uZZZZ\"] }]\n",
			"tenant.name"},
		"пароль store.dsn": {"store = { driver = \"\"\"x\", 'dsn' = \"postgres://u:SECRETxyz@h/db\", op_timeout = \"\\xZZ\" }\n",
			"store.driver"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(c.src), noEnv)

			require.Errorf(t, err, "незакрытая строка обязана отвергаться")
			assert.NotContainsf(t, err.Error(), "SECRETxyz", "отказ не показывает проглоченного: %v", err)
			assert.Containsf(t, err.Error(), fmt.Sprintf("ключ %q", c.key)+hiddenDetail+escapeHint,
				"отказ называет ключ незакрытой строки и подсказывает escape: %v", err)
		})
	}
}

// Секретный элемент в середине пути ключа (key.name, 'key' = { name = … })
// делает секретом и значение: последний элемент несекретный, но значение
// лежит под ключом подписи.
func TestSecretInTheMiddleOfKeyPathDoesNotShowTheValue(t *testing.T) {
	for name, line := range map[string]string{"key.name": "key.name = SECRETxyz", "'key' = { … }": "'key' = { name = SECRETxyz }"} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte("[[tenant]]\nid = \"a\"\n"+line+"\n"), noEnv)

			require.Errorf(t, err, "значение без кавычек обязано отвергаться")
			assert.NotContainsf(t, err.Error(), "SECRETxyz", "отказ не показывает значение: %v", err)
			assert.Containsf(t, err.Error(), `ключ "tenant.key.name"`+hiddenDetail, "отказ называет путь ключа: %v", err)
		})
	}
}

// Ключ, которого в схеме нет, может быть опечаткой в имени ключа подписи (KEY,
// kye, "key "), поэтому значение не показывается: текст разборщика остаётся
// только у известных несекретных ключей.
func TestParseErrorOfMisspelledKeyDoesNotShowTheValue(t *testing.T) {
	for _, key := range []string{"KEY", "kye", `"key "`} {
		t.Run(key, func(t *testing.T) {
			fsys := layout("config.toml", tenantsMain, "tenants.d/a.toml", "[[tenant]]\nid = \"a\"\n"+key+"=misspelledsecret\n")

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "значение без кавычек обязано отвергаться")
			assert.NotContainsf(t, err.Error(), "misspelledsecret", "отказ не показывает значение: %v", err)
			assert.Containsf(t, err.Error(), tenantsDir+"a.toml: разбор TOML: строка 3", "отказ называет место: %v", err)
			assert.Containsf(t, err.Error(), hiddenDetail, "текст разборщика скрыт: %v", err)
		})
	}
}

// Секрет — не только ключ подписи: диагностический ключ и строка подключения
// с паролем тоже. Отказ после разобранного значения на строке с секретом
// (разборщик тогда последним называет таблицу) называет ключ строки и
// значения не показывает. Parse без файловой системы ведёт себя так же.
func TestParseErrorOfOtherSecretsDoesNotShowTheValue(t *testing.T) {
	for name, c := range map[string]struct{ src, secret, key string }{
		"security.test_key":  {"[security]\ntest_key=bareTestSecret\n", "bareTestSecret", `ключ "security.test_key"`},
		"store.dsn":          {"[store]\ndsn=postgres://u:pass@h/db\n", "postgres", `ключ "store.dsn"`},
		"хвост после ключа":  {oneTenant[:len(oneTenant)-1] + " secrettail\n", "secrettail", `ключ "key"`},
		"встроенная таблица": {"tenant = [{ id = \"a\", key = inlinesecret }]\n", "inlinesecret", `ключ "tenant.key"`},
		// key_file — путь, но на его место вписывают сам ключ: ключ портала
		// без кавычек или содержимое PEM.
		"tenant.key_file": {"[[tenant]]\nid = \"a\"\nkey_file = barekeyfilesecret\n", "barekeyfilesecret",
			`ключ "tenant.key_file"`},
		"listener.tls.key_file": {"[[listener]]\n[listener.tls]\nkey_file = MHcCAQEEIpemsecret\n", "MHcCAQEEIpemsecret",
			`ключ "listener.tls.key_file"`},
		"хвост после key_file": {"[[tenant]]\nid = \"a\"\nkey_file = \"/run/secrets/a\" tailsecret\n", "tailsecret",
			`ключ "key_file"`},
		// Секрет публикации и путь к нему (ADR-0075) — те же секреты: пароль
		// Basic, а на месте пути — он сам.
		"tenant.publish_secret": {"[[tenant]]\nid = \"a\"\npublish_secret = barepublishsecret\n", "barepublishsecret",
			`ключ "tenant.publish_secret"`},
		"tenant.publish_secret_file": {"[[tenant]]\nid = \"a\"\npublish_secret_file = barepublishfile\n",
			"barepublishfile", `ключ "tenant.publish_secret_file"`},
		"publish_secret во встроенной таблице": {"tenant = [{ id = \"a\", publish_secret = inlinepublish }]\n",
			"inlinepublish", `ключ "tenant.publish_secret"`},
		"хвост после publish_secret": {"[[tenant]]\nid = \"a\"\npublish_secret = \"s\" tailpublishsecret\n",
			"tailpublishsecret", `ключ "publish_secret"`},
		"хвост после publish_secret_file": {
			"[[tenant]]\nid = \"a\"\npublish_secret_file = \"/run/secrets/p\" tailpublishfile\n", "tailpublishfile",
			`ключ "publish_secret_file"`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(c.src), noEnv)

			require.Errorf(t, err, "неразбираемое значение обязано отвергаться")
			assert.NotContainsf(t, err.Error(), c.secret, "отказ не показывает значение: %v", err)
			assert.Containsf(t, err.Error(), c.key+hiddenDetail, "отказ называет ключ: %v", err)
		})
	}
}

// Отказ типа значения ключа подписи значения не цитирует, подробность
// разборщика о типе сохраняется: по типу эксплуатант исправляет запись.
func TestTypeErrorOfSigningKeyKeepsDetailWithoutValue(t *testing.T) {
	for name, value := range map[string]string{"число": "7654321", "массив": `["arraysecret"]`} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", tenantsMain, "tenants.d/a.toml", "[[tenant]]\nid = \"a\"\nkey = "+value+"\n")

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "ключ не строкой обязан отвергаться")
			assert.NotContainsf(t, err.Error(), "7654321", "отказ не показывает значение: %v", err)
			assert.NotContainsf(t, err.Error(), "arraysecret", "отказ не показывает значение: %v", err)
			assert.Containsf(t, err.Error(), tenantsDir+`a.toml: разбор TOML: toml: line 3 (last key "tenant.key"): `+
				"incompatible types", "отказ типа сохраняет подробность разборщика: %v", err)
		})
	}
}

// Отказ разбора известного несекретного ключа сохраняет текст разборщика
// целиком: в нём подсказка, что записано не так. Отказ о повторном ключе
// значения не цитирует, и текст сохраняется тоже. Так же сохраняется текст
// отказа заголовка первой записи: он цитирует один знак, '\n', а не
// проглоченную строку.
func TestParseErrorOfPlainKeysKeepsDetail(t *testing.T) {
	for name, c := range map[string]struct{ src, want string }{
		"server.mode": {oneTenant + "[server]\nmode=standalonebare\n",
			`разбор TOML: toml: line 5 (last key "server.mode"): expected value but found "standalonebare" instead`},
		"повторный ключ": {"[[tenant]]\nid = \"a\"\nid = \"b\"\n",
			`разбор TOML: toml: line 3 (last key "tenant.id"): Key 'tenant.id' has already been defined.`},
		"заголовок первой записи": {"[[tenant]\n",
			`разбор TOML: toml: line 2: expected end of table array name delimiter ']', but got '\n' instead`},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(c.src), noEnv)

			require.Errorf(t, err, "неразбираемое значение обязано отвергаться")
			assert.Containsf(t, err.Error(), c.want, "отказ сохраняет текст разборщика: %v", err)
		})
	}
}

// В цепочке отказа нет исходного текста файла: ParseError разборщика хранит
// его целиком, и ErrorWithPosition напечатал бы строки с ключами, даже когда
// сам отказ — о несекретном ключе.
func TestParseErrorChainDoesNotKeepTheFile(t *testing.T) {
	_, _, err := Parse([]byte(defaultTenant("chainsecret0123456789abcdef012345")+"[server]\nmode=bare\n"), noEnv)

	require.Errorf(t, err, "значение без кавычек обязано отвергаться")
	var pe toml.ParseError
	require.ErrorAsf(t, err, &pe, "отказ несекретного ключа сохраняет ParseError: %v", err)
	assert.NotContainsf(t, pe.ErrorWithPosition(), "chainsecret", "ParseError в цепочке без исходного текста: %s",
		pe.ErrorWithPosition())
}

// [tenant] вместо [[tenant]] — частая описка: такой файл объявляет таблицу, а
// не арендатора. Отказ файла, который объявляет арендаторов (файла
// арендаторов или основного), называет описку, текст разборщика идёт после
// подсказки.
func TestTenantTableInsteadOfArrayIsHinted(t *testing.T) {
	table := "[tenant]\nid = \"a\"\nkey = \"" + key32 + "\"\n"
	for name, c := range map[string]struct {
		fsys []string
		file string
	}{
		"[tenant] в файле арендаторов": {[]string{"config.toml", tenantsMain, "tenants.d/a.toml", table},
			tenantsDir + "a.toml"},
		"одиночный [tenant.limits]": {[]string{"config.toml", tenantsMain, "tenants.d/a.toml",
			"[tenant.limits]\nmax_payload = 2048\n"}, tenantsDir + "a.toml"},
		"[tenant] в основном файле": {[]string{"config.toml", "[store]\ndsn = \"/tmp/s.db\"\n" + table}, mainFile},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := LoadFS(layout(c.fsys...), mainFile, noEnv, nil)

			require.Errorf(t, err, "таблица tenant вместо массива обязана отвергаться")
			assert.Containsf(t, err.Error(), c.file+": нужен [[tenant]], а не [tenant]: разбор TOML: toml:",
				"отказ называет файл, описку и причину разборщика: %v", err)
		})
	}
}

// Фрагменту подсказка [[tenant]] не даётся: арендаторы во фрагменте не
// допускаются, и совет записать их массивом увёл бы не туда.
func TestTenantTableInFragmentIsNotHinted(t *testing.T) {
	fsys := layout("config.toml", baseMain, "conf.d/a.toml", "[tenant]\nid = \"a\"\n")

	_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.Errorf(t, err, "таблица tenant во фрагменте обязана отвергаться")
	assert.Containsf(t, err.Error(), etcDir+"conf.d/a.toml: разбор TOML: toml:", "отказ называет фрагмент: %v", err)
	assert.NotContainsf(t, err.Error(), "нужен [[tenant]]", "фрагменту [[tenant]] не советуют: %v", err)
}
