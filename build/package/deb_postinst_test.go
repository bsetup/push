package packaging

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPostinstCreatesSystemUserAndOpensConfigToIt(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	configure := caseBranch(t, commands(string(readTree(t, dest, "/DEBIAN/postinst"))), "configure")

	// useradd, а не adduser: в базовой установке Debian 13 пакета adduser нет,
	// а useradd приезжает с passwd (Priority: required) в обоих дистрибутивах.
	assert.Containsf(t, configure, "useradd --system", "пользователь пакета обязан быть системным")
	assert.NotContainsf(t, configure, "adduser", "adduser недоступен на чистой Debian 13")
	assert.Containsf(t, configure, "--no-create-home", "домашний каталог сервису не нужен")
	assert.Containsf(t, configure, "nologin", "у системного пользователя не должно быть шелла")
	assert.Containsf(t, configure, serviceUser, "имя пользователя обязано совпадать с User= юнита")

	// Дерево пакета распаковывается от root:root — группу конфигу проставляет
	// postinst, иначе процесс юнита не прочитает собственную конфигурацию.
	chown := installLine(t, configure, "chown ")
	assert.Equalf(t, "root:"+serviceUser, chown[1], "конфиги обязаны принадлежать root и группе сервиса: %v", chown)
	assert.ElementsMatchf(t, []string{installedConfig, installedEnv}, chown[2:], "chown обязан задевать обе конфигурации")
	chmod := installLine(t, configure, "chmod ")
	assert.Equalf(t, "0640", chmod[1], "права конфигураций обязаны быть восстановлены явно: %v", chmod)
	assert.ElementsMatchf(t, []string{installedConfig, installedEnv}, chmod[2:], "chmod обязан задевать обе конфигурации")
}

// П10-07: группа заводится отдельно от пользователя. С --user-group useradd
// отказывает, если одноимённая группа уже есть (осталась от прежней
// установки или заведена администратором), и пакет застревает в состоянии
// «распакован, но не настроен».
func TestPostinstCreatesGroupSeparatelyFromUser(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	configure := caseBranch(t, commands(string(readTree(t, dest, "/DEBIAN/postinst"))), "configure")

	group := strings.Index(configure, "groupadd --system "+serviceUser)
	user := strings.Index(configure, "useradd --system")
	require.Positivef(t, group, "postinst обязан заводить группу %s сам (groupadd --system):\n%s", serviceUser, configure)
	assert.Lessf(t, group, user, "группа заводится раньше пользователя, который в неё входит")
	assert.Containsf(t, configure, "getent group "+serviceUser, "группа заводится, только если её нет")
	assert.Containsf(t, configure, "getent passwd "+serviceUser, "пользователь заводится, только если его нет")
	assert.Containsf(t, configure, "--gid "+serviceUser, "пользователь входит в уже существующую группу")
	assert.NotContainsf(t, configure, "--user-group", "--user-group отказывает при оставшейся группе (П10-07)")
}

// П10-11: права каталогов данных и журналов держит смысл, а не цитата в
// документации, — саботаж 0750 → 0755 в postinst аудит не поймал. Каталог,
// который заводит postinst, обязан совпадать с тем, что заводит юнит
// (StateDirectory/LogsDirectory): владелец — сервис, права — 0750.
func TestPostinstOwnsStateAndLogDirectoriesLikeTheUnit(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	configure := caseBranch(t, commands(string(readTree(t, dest, "/DEBIAN/postinst"))), "configure")
	u := readUnit(t)

	for dir, modeKey := range map[string]string{stateDir: "StateDirectoryMode", logDir: "LogsDirectoryMode"} {
		line := installLine(t, configure, "install -d", dir)
		flags := map[string]string{}
		for i := 0; i+1 < len(line); i++ {
			if strings.HasPrefix(line[i], "-") && len(line[i]) == 2 {
				flags[line[i]] = line[i+1]
			}
		}

		assert.Equalf(t, serviceUser, flags["-o"], "владелец %s — пользователь сервиса: %v", dir, line)
		assert.Equalf(t, serviceUser, flags["-g"], "группа %s — группа сервиса: %v", dir, line)
		assert.Equalf(t, "0750", flags["-m"], "права %s — 0750: данные и журналы не читаются посторонними: %v", dir, line)
		assert.Equalf(t, flags["-m"], u.one(t, "Service", modeKey),
			"права %s в postinst и %s юнита обязаны совпадать — иначе их меняет первый же старт", dir, modeKey)
	}
}

// installLine — поля первой строки скрипта, начинающейся с prefix и
// содержащей все слова want.
func installLine(t *testing.T, script, prefix string, want ...string) []string {
	t.Helper()
	for _, line := range strings.Split(script, "\n") {
		fields := strings.Fields(line)
		if !strings.HasPrefix(strings.TrimSpace(line), prefix) {
			continue
		}
		var all = true
		for _, w := range want {
			if !slices.Contains(fields, w) {
				all = false
			}
		}
		if all {
			return fields
		}
	}
	require.Failf(t, "строка не найдена", "в скрипте нет строки %q со словами %v:\n%s", prefix, want, script)
	return nil
}

// ADR-0006: процесс с пустым security.key не стартует. postinst не
// придумывает ключ и не правит conffile (Debian Policy §10.7.3) — он
// печатает, что администратору сделать.
func TestPostinstNeitherInventsAKeyNorEditsTheConffile(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	body := string(readTree(t, dest, "/DEBIAN/postinst"))

	for _, forbidden := range []string{"sed -i", ">>", "urandom", "openssl rand", "uuidgen", "tee "} {
		assert.NotContainsf(t, body, forbidden,
			"postinst не вправе ни править conffile, ни выдумывать ключ подписи: найдено %q", forbidden)
	}

	assert.Containsf(t, body, "security.key", "postinst обязан назвать ключ, без которого сервер не стартует")
	assert.Containsf(t, body, "BSPUSH_SECURITY_KEY", "postinst обязан назвать переменную окружения с ключом")
	assert.Containsf(t, body, "BX_PUSH_SECURITY_KEY", "postinst обязан назвать переменную, которую выставляет bitrix-env")
}

// ADR-0031: пакет не включает и не запускает юнит. Ключ подписи пуст, старт
// всё равно отказал бы (ADR-0006), а провалившийся postinst оставил бы пакет
// в состоянии «распакован, но не настроен».
func TestPostinstDoesNotEnableOrStartTheService(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	body := commands(string(readTree(t, dest, "/DEBIAN/postinst")))

	assert.NotContainsf(t, body, " enable", "включение юнита — решение администратора, а не установки")
	assert.NotContainsf(t, body, " start", "старт с пустым ключом подписи всё равно откажет (ADR-0006)")
	assert.Containsf(t, body, "daemon-reload", "systemd обязан узнать о новом юните")
	assert.Containsf(t, body, "try-restart",
		"апгрейд обязан подхватывать новый бинарь, но только если сервис уже был запущен")
}
