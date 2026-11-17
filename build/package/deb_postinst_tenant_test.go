package packaging

import (
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hexKey — ключ, который пишет postinst: 32 байта в 64 знаках hex.
var hexKey = regexp.MustCompile(`^[0-9a-f]{64}$`)

// generatedKey — key портала default из файла, который создал postinst,
// собранного вместе с conffile пакета так, как его соберёт сервер.
func generatedKey(t *testing.T, m *maintainer) string {
	t.Helper()
	cfg, warnings, err := load(os.DirFS(m.root), nil)
	require.NoErrorf(
		t,
		err,
		"conffile пакета с созданным файлом портала обязан проходить валидацию:\n%s",
		joined(warnings),
	)
	require.Lenf(t, cfg.TenantList, 1, "портал один — default: %+v", cfg.TenantList)
	assert.Equalf(t, "default", cfg.TenantList[0].ID, "id портала")
	assert.Equalf(t, defaultTenantPath, "/"+cfg.TenantList[0].Origin(), "портал — из tenants.d/default.toml")
	return cfg.TenantList[0].Key
}

// Типовая установка работает сразу (NFR-34, ADR-0073): первая установка
// создаёт tenants.d/default.toml с порталом default и случайным ключом —
// файл 0640 root:bsetup-pushd, записанный во временный рядом и
// переименованный, без временных остатков. Апгрейд файл портала не создаёт:
// портал на апгрейде — забота администратора, а не пакета.
func TestPostinstGeneratesDefaultTenantOnlyOnFirstInstall(t *testing.T) {
	m := newMaintainer(t).file(installedConfig, readSource(t, conffileSource))

	r := m.firstInstall()

	require.NoErrorf(t, r.err, "первая установка обязана пройти:\n%s", r.out)
	key := generatedKey(t, m)
	assert.Regexpf(t, hexKey, key, "ключ портала — 64 знака hex")
	assert.NotContainsf(t, r.out, key, "вывод установки уходит в журналы apt и Ansible — ключа в нём нет:\n%s", r.out)
	info, err := os.Stat(m.path(defaultTenantPath))
	require.NoError(t, err)
	assert.Equalf(t, fs.FileMode(0o640), info.Mode().Perm(), "файл с ключом портала открыт только группе сервиса")
	var owned, moded string
	for _, line := range r.calls("chown") {
		owned = strings.TrimPrefix(line, "chown root:"+serviceUser+" ")
	}
	for _, line := range r.calls("chmod") {
		moded = strings.TrimPrefix(line, "chmod 0640 ")
	}
	assert.Truef(t, strings.HasPrefix(owned, m.path(etcTenantsD+"/.default.toml.")),
		"владелец и группа ставятся временному файлу до переименования: %q", owned)
	assert.Equalf(t, owned, moded, "права — тому же временному файлу, до переименования:\n%s", r.log)
	entries, err := os.ReadDir(m.path(etcTenantsD))
	require.NoError(t, err)
	require.Lenf(t, entries, 1, "в tenants.d — только default.toml, временного файла не осталось: %v", entries)
	assert.Containsf(t, r.out, defaultTenantPath, "postinst называет файл с ключом:\n%s", r.out)

	u := newMaintainer(t).file(installedConfig, readSource(t, conffileSource))
	r = u.upgrade()

	require.NoErrorf(t, r.err, "апгрейд обязан пройти:\n%s", r.out)
	assert.NoFileExistsf(t, u.path(defaultTenantPath), "апгрейд портала не создаёт")
	assert.Emptyf(t, r.calls("od"), "апгрейд ключа не генерирует:\n%s", r.log)
	assert.Emptyf(t, r.out, "апгрейд молчит:\n%s", r.out)
}

// Существующий файл портала не перезаписывается никогда, а любой файл
// tenants.d/*.toml значит, что порталы уже есть, — даже при первой установке
// (каталог заполнил администратор или осталась прежняя установка). Скрытый
// файл и файл не на .toml порталом не считаются: их не читает и сервер.
// О случайном ключе установка говорит, только если создала его сама: файл
// администратора случайным она не называет.
func TestPostinstDoesNotOverwriteExistingTenantFiles(t *testing.T) {
	const own = "[[tenant]]\nid = \"default\"\nkey = \"ключ-портала-который-вписал-администратор\"\n"
	for name, c := range map[string]struct {
		existing  string
		generated bool
	}{
		"default.toml администратора": {defaultTenantPath, false},
		"другой файл порталов":        {etcTenantsD + "/portals.toml", false},
		"только скрытый файл":         {etcTenantsD + "/.portals.toml", true},
		"только файл не на .toml":     {etcTenantsD + "/portals.toml.bak", true},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMaintainer(t).file(installedConfig, readSource(t, conffileSource)).file(c.existing, own)

			r := m.firstInstall()

			require.NoErrorf(t, r.err, "первая установка обязана пройти:\n%s", r.out)
			body, err := os.ReadFile(m.path(c.existing))
			require.NoError(t, err)
			assert.Equalf(t, own, string(body), "файл администратора %s не тронут", c.existing)
			if c.generated {
				assert.Regexpf(t, hexKey, generatedKey(t, m), "%s порталом не считается — default создан", c.existing)
				assert.Containsf(t, r.out, "случайный", "о созданном ключе установка говорит:\n%s", r.out)
				return
			}
			assert.Emptyf(t, r.calls("od"), "порталы уже есть — ключ не генерируется:\n%s", r.log)
			assert.NotContainsf(t, r.out, "случайный", "ключ администратора установка случайным не называет:\n%s", r.out)
			if c.existing != defaultTenantPath {
				assert.NoFileExistsf(t, m.path(defaultTenantPath), "default.toml рядом с порталами администратора не создан")
			}
		})
	}
}

// Ключ — 32 байта /dev/urandom через od из coreutils (Essential), а не
// openssl, которого в минимальной системе нет: 64 знака hex, у каждой
// установки свой.
func TestGeneratedKeyIs64HexFromURandom(t *testing.T) {
	keys := map[string]bool{}
	for range 2 {
		m := newMaintainer(t).file(installedConfig, readSource(t, conffileSource))

		r := m.firstInstall()

		require.NoErrorf(t, r.err, "первая установка обязана пройти:\n%s", r.out)
		calls := r.calls("od")
		require.Lenf(t, calls, 1, "ключ — один вызов od:\n%s", r.log)
		assert.Equalf(t, []string{"od", "-An", "-tx1", "-N32", "/dev/urandom"}, strings.Fields(calls[0]),
			"od читает ровно 32 байта /dev/urandom и печатает их hex")
		key := generatedKey(t, m)
		assert.Regexpf(t, hexKey, key, "ключ — 64 знака hex в нижнем регистре")
		keys[key] = true
	}
	assert.Lenf(t, keys, 2, "две установки — два разных ключа: %v", keys)
}

// Ключ, которого od не отдал целиком, — отказ установки, а не портал с ключом
// короче 32 байт или пустым: такой ключ проще подобрать, а пустой сервер
// отвергнет при старте. Ни файла портала, ни временного файла не остаётся.
func TestPostinstRefusesAGeneratedKeyThatIsNotSixtyFourHex(t *testing.T) {
	for name, out := range map[string]string{
		"короче 64 знаков": "00 11 22 33",
		"не hex":           strings.Repeat("zz ", 32),
	} {
		t.Run(name, func(t *testing.T) {
			m := newMaintainer(t).with("SHIM_OD_OUT="+out).file(installedConfig, readSource(t, conffileSource))

			r := m.firstInstall()

			require.Errorf(t, r.err, "негодный ключ обязан провалить postinst:\n%s", r.out)
			assert.Containsf(t, r.out, "случайный ключ из /dev/urandom не получен", "отказ называет причину:\n%s", r.out)
			entries, err := os.ReadDir(m.path(etcTenantsD))
			require.NoError(t, err)
			assert.Emptyf(t, entries, "в tenants.d ни портала с негодным ключом, ни временного файла: %v", entries)
		})
	}
}

// Совет второму порталу в поставке — шапка tenants.d/default.toml, вывод
// установки и образец tenants.d/example.toml — посылает браузер к hosts или
// префиксу пути, а client_id называет только публикацией: браузер обычного
// режима clientId не предъявляет (FR-64). Совет «hosts или client_id» увёл бы
// администратора к конфигурации, где подписки портала получают 4025.
func TestTenantAdviceSendsBrowsersToHostsNotClientID(t *testing.T) {
	m := newMaintainer(t).file(installedConfig, readSource(t, conffileSource))
	r := m.firstInstall()
	require.NoErrorf(t, r.err, "первая установка обязана пройти:\n%s", r.out)
	header, err := os.ReadFile(m.path(defaultTenantPath))
	require.NoError(t, err)

	for name, text := range map[string]string{
		"шапка default.toml":   string(header),
		"вывод установки":      r.out,
		"образец example.toml": readSample(t, "tenants.d/example.toml"),
	} {
		flat := strings.Join(strings.Fields(strings.ReplaceAll(text, "#", " ")), " ")
		assert.NotRegexpf(t, `hosts( \(домен портала\))? или client_id`, flat,
			"%s: client_id браузер не предъявляет — совет «hosts или client_id» ложен:\n%s", name, text)
		assert.Containsf(t, flat, "префикс", "%s: совет называет префикс пути /<id>/:\n%s", name, text)
		assert.Containsf(t, flat, "client_id называет только публикацию", "%s: client_id — для публикации:\n%s", name, text)
		assert.Containsf(t, flat, "path_to_publish", "%s: где задаётся clientId публикации:\n%s", name, text)
	}
}
