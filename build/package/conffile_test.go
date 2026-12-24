package packaging

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"maps"
	"slices"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// conffileSource — исходник /etc/bsetup-pushd/config.toml пакета.
const conffileSource = "config/config.toml"

// conffileKeys — закрытый список ключей conffile пакета и причина каждого.
// Conffile не правят (ADR-0073): всё, что в нём названо, администратор меняет
// фрагментом conf.d, а всё, что не названо, приходит умолчанием режима с
// бинарём — правка умолчаний в новой версии доходит до установок, а не
// застывает в файле. Новый ключ — новое решение, а не дописанная строка.
var conffileKeys = map[string]string{
	"include": "фрагменты conf.d — место правок администратора (ADR-0068)",
	"listener.address": "пара на loopback под nginx этой машины; порты — upstream'ы nginx " +
		"(site/content/docs/deployment/nginx.md), первые порты bitrix-env",
	"listener.routes":          "sub на 8010, pub и rest на 9010: доверенный pub — отдельно от подписки",
	"security.trusted_proxies": "nginx этой машины — доверенный прокси: адрес клиента — из его X-Forwarded-For",
	"tenants.include":          "порталы — файлы tenants.d; default.toml создаёт postinst (ADR-0073)",
	"store.dsn":                "база — в StateDirectory юнита; умолчание режима — пустой путь",
}

// Conffile называет только ключи закрытого списка — и все из них.
func TestConffileNamesOnlyKeysWithAReason(t *testing.T) {
	var doc map[string]any
	md, err := toml.Decode(readSource(t, conffileSource), &doc)
	require.NoErrorf(t, err, "conffile обязан разбираться как TOML")

	var keys []string
	for _, k := range md.Keys() {
		if kind := md.Type(k...); kind == "Hash" || kind == "ArrayHash" {
			continue // таблица, а не ключ
		}
		if name := k.String(); !slices.Contains(keys, name) {
			keys = append(keys, name)
		}
	}
	slices.Sort(keys)

	assert.Equalf(t, slices.Sorted(maps.Keys(conffileKeys)), keys,
		"conffile называет только ключи закрытого списка, у каждого — причина")
}

// Типовая установка (NFR-34): conffile вместе с файлом портала, который создаёт
// postinst, даёт режим standalone с парой слушателей на loopback под nginx,
// фрагментами conf.d и порталами tenants.d. Остальное совпадает с пресетом
// standalone, потому что пакет ставит тот же процесс.
func TestConffileIsStandaloneWithLoopbackPairAndIncludes(t *testing.T) {
	fsys := layout(readSource(t, conffileSource), map[string]string{"tenants.d/default.toml": defaultTenantFile(testKey)})

	got, warnings, err := load(fsys, nil)

	require.NoErrorf(t, err, "conffile с файлом портала обязан проходить валидацию")
	assert.Emptyf(t, warnings, "типовая установка не предупреждает ни о чём:\n%s", joined(warnings))
	assert.Equalf(t, []config.Listener{
		{Address: "127.0.0.1:8010", Routes: []string{config.RouteSub}},
		{Address: "127.0.0.1:9010", Routes: []string{config.RoutePub, config.RouteRest}},
	}, got.Listeners, "пара слушателей — на loopback, под nginx этой машины")
	assert.Equalf(t, []string{"127.0.0.1/32"}, got.Security.TrustedProxies, "nginx этой машины — доверенный прокси")
	assert.Equalf(t, []string{"conf.d/*.toml"}, got.Include, "фрагменты — conf.d рядом с основным файлом")
	assert.Equalf(t, []string{"tenants.d/*.toml"}, got.Tenants.Include, "порталы — tenants.d рядом с основным файлом")
	assert.Equalf(t, map[string]string{"default": etcDir + "/tenants.d/default.toml"}, tenantOrigins(got),
		"портал default — из файла tenants.d, а не из conffile")

	preset, _, err := config.Parse([]byte(readSample(t, "standalone.toml")),
		func(name string) (string, bool) {
			if name == "BSPUSH_TENANT_DEFAULT_KEY" {
				return testKey, true
			}
			return "", false
		})
	require.NoErrorf(t, err, "пресет standalone с ключом")
	want := settingsOf(preset)
	want.Listeners, want.Security.TrustedProxies = got.Listeners, got.Security.TrustedProxies
	assert.Equalf(t, want, settingsOf(got),
		"кроме слушателей и доверенного nginx conffile даёт ту же конфигурацию, что пресет standalone")
}

// Conffile не меняется между версиями без решения. Его не правят (правки
// живут в conf.d и tenants.d), поэтому нетронутый conffile dpkg на апгрейде
// заменяет молча. Но правивший всё же найдётся: изменённый в пакете conffile,
// который администратор тоже правил, даёт вопрос dpkg на апгрейде, а без tty
// отказ установки (site/content/docs/deployment/upgrade.md). Поэтому правка
// любого из файлов требует решения, а её последствие для апгрейда описывают
// заметки к выпуску.
// Суммы: config.toml в редакции ADR-0074 (--collect в команде проверки),
// logrotate — ADR-0070; термины в обоих — по docs/development/style.md §4.
func TestConffilesStayTheSameBetweenVersions(t *testing.T) {
	frozen := map[string]string{
		conffileSource:           "69415d2772a09b833d3aaea69120c689e91ec55ab3c3ec5ae11da5f59aae9977",
		"logrotate/bsetup-pushd": "11b1b64a736164547ba15366373e881f4c64576a32e7b5f06d23c069d43dc8fe",
	}

	for name, want := range frozen {
		sum := sha256.Sum256([]byte(readSource(t, name)))

		assert.Equalf(t, want, hex.EncodeToString(sum[:]),
			"conffile %s изменился: у администратора, правившего его, апгрейд спросит, чей файл оставить", name)
	}
}

// Пакет ставит этот conffile и открывает его только группе сервиса, как и
// каталоги conf.d и tenants.d рядом (site/content/docs/deployment/debian.md).
func TestPackageInstallsTheMinimalConffile(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	assert.Equalf(t, readSource(t, conffileSource), string(readTree(t, dest, installedConfig)),
		"/etc/bsetup-pushd/config.toml пакета — conffile из build/package/config, а не копия пресета")
	assert.Equalf(t, fs.FileMode(0o640), modeOf(t, dest, installedConfig),
		"основной файл открыт только группе сервиса, как каталоги с ключами порталов рядом")
}
