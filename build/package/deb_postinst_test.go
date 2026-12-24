package packaging

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPostinstCreatesSystemUser(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	configure := caseBranch(t, commands(string(readTree(t, dest, "/DEBIAN/postinst"))), "configure")

	assert.Containsf(t, configure, "useradd --system", "пользователь пакета обязан быть системным")
	assert.NotContainsf(t, configure, "adduser", "adduser недоступен на чистой Debian 13")
	assert.Containsf(t, configure, "--no-create-home", "домашний каталог сервису не нужен")
	assert.Containsf(t, configure, "nologin", "у системного пользователя не должно быть шелла")
	assert.Containsf(t, configure, serviceUser, "имя пользователя обязано совпадать с User= юнита")
}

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
	assert.NotContainsf(t, configure, "--user-group", "--user-group отказывает при оставшейся группе")
}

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

func TestPostinstNeverEditsTheConffileAndTakesTheKeyFromURandom(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	body := commands(string(readTree(t, dest, "/DEBIAN/postinst")))

	for _, forbidden := range []string{"sed -i", ">>", "tee ", "openssl", "uuidgen"} {
		assert.NotContainsf(
			t,
			body,
			forbidden,
			"postinst не правит файлов на месте и не берёт ключ мимо /dev/urandom: найдено %q",
			forbidden,
		)
	}
	for _, line := range strings.Split(body, "\n") {
		if !strings.Contains(line, installedConfig) {
			continue
		}
		fields := strings.Fields(line)
		readOnly := slices.Contains([]string{"chown", "chmod", "if"}, fields[0]) ||
			fields[0] == installedBinary && fields[1] == "config"
		assert.Truef(t, readOnly, "основной файл postinst только проверяет и открывает сервису: %s", strings.TrimSpace(line))
		assert.NotRegexpf(t, `>\s*`+regexp.QuoteMeta(installedConfig), line,
			"вывод в основной файл не перенаправляется: %s", strings.TrimSpace(line))
	}
	assert.Containsf(t, body, "od -An -tx1 -N32 /dev/urandom", "ключ портала — 32 байта /dev/urandom")
	assert.NotContainsf(t, body, "BSPUSH_SECURITY_KEY",
		"postinst не вправе называть переменную, которую сервер не читает (ADR-0067)")
}
