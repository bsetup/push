package packaging

import (
	"io/fs"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var maintainerScripts = []string{"/DEBIAN/postinst", "/DEBIAN/prerm", "/DEBIAN/postrm"}

// commands оставляет от скрипта только исполняемую часть: без комментариев и
// без тел heredoc. Инструкция, которую postinst печатает администратору,
// законно называет и systemctl enable, и путь к конфигу — спрашивать с неё
// как с кода значило бы запрещать понятный текст ради формы проверки.
func commands(script string) string {
	var kept []string
	delimiter := ""
	for _, line := range strings.Split(script, "\n") {
		if delimiter != "" {
			if strings.TrimSpace(line) == delimiter {
				delimiter = ""
			}
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if _, rest, ok := strings.Cut(line, "<<"); ok {
			delimiter = strings.Trim(strings.Fields(rest)[0], "'\"-")
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// caseBranch возвращает тело ветки case по её метке. Метка ищется среди
// альтернатив (`remove|deconfigure)`), потому что ветка одна на несколько
// аргументов dpkg, а спрашивают о каждом по отдельности.
func caseBranch(t *testing.T, script, label string) string {
	t.Helper()

	lines := strings.Split(script, "\n")
	for i, line := range lines {
		head, _, ok := strings.Cut(strings.TrimSpace(line), ")")
		if !ok {
			continue
		}
		var matched bool
		for _, alt := range strings.Split(head, "|") {
			if strings.TrimSpace(alt) == label {
				matched = true
			}
		}
		if !matched {
			continue
		}
		var body []string
		for _, tail := range lines[i+1:] {
			if strings.Contains(tail, ";;") {
				return strings.Join(body, "\n")
			}
			body = append(body, tail)
		}
	}
	require.Failf(t, "ветка не найдена", "в скрипте нет ветки case для аргумента dpkg %q", label)
	return ""
}

func TestMaintainerScriptsAreExecutablePosixShell(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	for _, name := range maintainerScripts {
		body := string(readTree(t, dest, name))

		assert.Equalf(t, fs.FileMode(0o755), modeOf(t, dest, name), "%s обязан быть исполняемым — его запускает dpkg", name)
		assert.Truef(t, strings.HasPrefix(body, "#!/bin/sh\n"), "%s обязан начинаться с #!/bin/sh", name)
		assert.Containsf(t, body, "\nset -e\n", "%s без set -e продолжает работу после первой же неудачи", name)

		cmd := exec.Command("sh", "-n", inTree(t, dest, name))
		out, err := cmd.CombinedOutput()
		assert.NoErrorf(t, err, "%s не разбирается оболочкой:\n%s", name, out)
	}
}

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

	assert.NotContainsf(t, body, "systemctl enable", "включение юнита — решение администратора, а не установки")
	assert.NotContainsf(t, body, "systemctl start", "старт с пустым ключом подписи всё равно откажет (ADR-0006)")
	assert.Containsf(t, body, "daemon-reload", "systemd обязан узнать о новом юните")
	assert.Containsf(t, body, "try-restart",
		"апгрейд обязан подхватывать новый бинарь, но только если сервис уже был запущен")
}

func TestPrermStopsTheServiceOnRemovalButNotOnUpgrade(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	body := string(readTree(t, dest, "/DEBIAN/prerm"))

	assert.Containsf(t, caseBranch(t, body, "remove"), "systemctl stop",
		"перед удалением пакета сервис обязан быть остановлен")
	assert.NotContainsf(t, caseBranch(t, body, "upgrade"), "systemctl stop",
		"на апгрейде остановка лишняя: новый бинарь подхватывает try-restart из postinst")
}

// П10-08: автозапуск снимается в prerm, пока файл юнита ещё на месте. В
// postrm его уже нет, и systemctl disable печатал «Failed to disable unit:
// Unit file bsetup-pushd.service does not exist» на каждом удалении и purge.
func TestAutostartIsDroppedWhileTheUnitFileStillExists(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	prerm := commands(string(readTree(t, dest, "/DEBIAN/prerm")))
	postrm := commands(string(readTree(t, dest, "/DEBIAN/postrm")))

	assert.Containsf(t, caseBranch(t, prerm, "remove"), "systemctl disable",
		"автозапуск снимается при удалении пакета — в prerm, пока юнит существует")
	assert.NotContainsf(t, caseBranch(t, prerm, "deconfigure"), "systemctl disable",
		"deconfigure — не удаление: после него пакет настраивают снова")
	assert.NotContainsf(t, postrm, "systemctl disable",
		"в postrm файла юнита уже нет — disable только шумит в выводе dpkg")
}

func TestPostrmKeepsDataOnRemoveAndDropsItOnPurge(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	body := string(readTree(t, dest, "/DEBIAN/postrm"))

	purge := caseBranch(t, body, "purge")
	for _, dir := range []string{stateDir, logDir} {
		assert.Containsf(t, purge, dir, "purge обязан убрать %s — иначе «полное удаление» оставляет данные", dir)
	}

	remove := caseBranch(t, body, "remove")
	for _, dir := range []string{stateDir, logDir} {
		assert.NotContainsf(t, remove, dir,
			"remove обязан оставить %s: пакет снимают и ставят обратно, а история переписки не одноразовая", dir)
	}

	// Учётную запись не удаляем: за ней могут остаться файлы вне каталогов
	// пакета, и удаление uid отдало бы их следующему системному пользователю.
	for _, forbidden := range []string{"deluser", "userdel", "delgroup", "groupdel"} {
		assert.NotContainsf(t, body, forbidden, "postrm не вправе удалять учётную запись: найдено %q", forbidden)
	}
}

// В контейнере или chroot systemd нет вовсе, а установка пакета обязана
// проходить: dpkg -i там делают при сборке образов.
func TestMaintainerScriptsCallSystemctlOnlyWhenSystemdIsRunning(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	for _, name := range maintainerScripts {
		for _, line := range strings.Split(commands(string(readTree(t, dest, name))), "\n") {
			if !strings.Contains(line, "systemctl") {
				continue
			}
			assert.Containsf(t, line, "/run/systemd/system",
				"вызов systemctl в %s не защищён проверкой живого systemd: %s", name, strings.TrimSpace(line))
		}
	}
}

func TestMaintainerScriptsRefuseUnknownArgument(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	for _, name := range maintainerScripts {
		body := string(readTree(t, dest, name))

		assert.Containsf(t, caseBranch(t, body, "*"), "exit 1",
			"%s обязан отказывать на неизвестном аргументе dpkg, а не молча завершаться успехом", name)
	}
}
