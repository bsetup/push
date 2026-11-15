package packaging

import (
	"io/fs"
	"os/exec"
	"regexp"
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

// systemdGuard — проверка живого systemd в условии if.
const systemdGuard = "[ -d /run/systemd/system ]"

// unguardedSystemdCalls — строки скрипта, которые зовут systemctl,
// deb-systemd-invoke или systemd-run вне проверки живого systemd: ни в той же
// строке, ни в ветке then охватывающего if с ней. Ветка else такого if — уже
// без systemd.
func unguardedSystemdCalls(script string) []string {
	var frames []bool // охраняет ли текущая ветка каждого открытого if
	var bad []string
	for _, line := range strings.Split(script, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "if "):
			frames = append(frames, strings.Contains(trimmed, systemdGuard))
		case strings.HasPrefix(trimmed, "elif "):
			frames[len(frames)-1] = strings.Contains(trimmed, systemdGuard)
		case trimmed == "else":
			frames[len(frames)-1] = false
		case trimmed == "fi" || strings.HasPrefix(trimmed, "fi;"):
			frames = frames[:len(frames)-1]
		}
		if !strings.Contains(trimmed, "systemctl") && !strings.Contains(trimmed, "deb-systemd-invoke") &&
			!strings.Contains(trimmed, "systemd-run") {
			continue
		}
		if !strings.Contains(trimmed, systemdGuard) && !slices.Contains(frames, true) {
			bad = append(bad, trimmed)
		}
	}
	return bad
}

// В контейнере или chroot systemd нет вовсе, а установка пакета обязана
// проходить: dpkg -i там делают при сборке образов. systemctl,
// deb-systemd-invoke и systemd-run зовутся только при живом systemd; deb-systemd-helper —
// всегда: ссылки автозапуска и своё состояние он ведёт и без него, и сервис
// образа поднимется на первой загрузке.
func TestMaintainerScriptsCallSystemctlOnlyWhenSystemdIsRunning(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	for _, name := range maintainerScripts {
		body := commands(string(readTree(t, dest, name)))
		assert.Emptyf(t, unguardedSystemdCalls(body), "%s зовёт systemd без проверки, что он работает", name)
		for _, line := range strings.Split(body, "\n") {
			if strings.Contains(line, "deb-systemd-helper") {
				assert.NotContainsf(t, line, systemdGuard,
					"%s: deb-systemd-helper ведёт ссылки и без systemd — проверка лишняя: %s", name, strings.TrimSpace(line))
			}
		}
	}
	// Проверка проверки: вызов в ветке else охраняющего if — вне охраны.
	assert.Equalf(t, []string{"systemctl daemon-reload"},
		unguardedSystemdCalls("if [ -d /run/systemd/system ]; then\n:\nelse\nsystemctl daemon-reload\nfi"),
		"ветка else проверки живого systemd — без systemd")
	assert.Equalf(t, []string{"systemd-run --wait true"}, unguardedSystemdCalls("systemd-run --wait true"),
		"systemd-run без проверки — тоже вне охраны")
}

func TestMaintainerScriptsRefuseUnknownArgument(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	for _, name := range maintainerScripts {
		body := string(readTree(t, dest, name))

		assert.Containsf(t, caseBranch(t, body, "*"), "exit 1",
			"%s обязан отказывать на неизвестном аргументе dpkg, а не молча завершаться успехом", name)
	}
}

// Запуском и остановкой юнита maintainer-скрипты управляют через
// deb-systemd-invoke, а автозапуском — через deb-systemd-helper, оба из
// init-system-helpers, как dh_installsystemd: первый уважает policy-rc.d,
// второй уважает отключение администратором, а пакет в bookworm и trixie
// Essential: yes, и зависимость сверх passwd не нужна. systemctl остаётся для
// daemon-reload и для is-active. Исключение is-active — потому что он только
// спрашивает: состояния юнита не меняет, и policy-rc.d, который решает о
// действиях со службой, его не касается. По нему postinst говорит, работает
// ли сервис после запуска, — deb-systemd-invoke start отвечает 0 и на запрет
// policy-rc.d, и на отключённый юнит, — и решает, проверять ли на апгрейде
// конфигурацию новым бинарём: перед перезапуском проверяется только
// работающий сервис (ADR-0074).
func TestMaintainerScriptsStartAndStopThroughDebSystemdInvoke(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	for _, name := range maintainerScripts {
		for _, line := range strings.Split(commands(string(readTree(t, dest, name))), "\n") {
			if !strings.Contains(line, "systemctl") {
				continue
			}
			assert.Truef(t, strings.Contains(line, "systemctl daemon-reload") ||
				strings.Contains(line, "systemctl --quiet is-active "+unitName),
				"%s зовёт systemctl не для daemon-reload и is-active — запуск, остановка и автозапуск идут через "+
					"deb-systemd-invoke и deb-systemd-helper: %s", name, strings.TrimSpace(line))
		}
	}
	postinst := commands(string(readTree(t, dest, "/DEBIAN/postinst")))
	assert.Containsf(t, postinst, "deb-systemd-invoke start "+unitName, "первая установка запускает сервис")
	assert.Containsf(t, postinst, "deb-systemd-invoke try-restart "+unitName,
		"апгрейд подхватывает бинарь через deb-systemd-invoke")
}

// lintian ищет systemctl в начале команды по всему тексту скрипта, включая
// инструкцию администратору в heredoc; подавлять тег ради текста значило бы
// спрятать и будущий настоящий вызов. Ни одна строка скрипта не начинается с
// systemctl, кроме daemon-reload, — правило lintian 2.122 дословно.
func TestNoScriptLineLooksLikeASystemctlCallToLintian(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	lintianRule := regexp.MustCompile(`^(?:.+;)?\s*systemctl\b`)

	for _, name := range maintainerScripts {
		for i, line := range strings.Split(string(readTree(t, dest, name)), "\n") {
			if lintianRule.MatchString(line) && !strings.Contains(line, "daemon-reload") {
				assert.Failf(t, "строка похожа на вызов systemctl", "%s:%d: %s", name, i+1, line)
			}
		}
	}
}

// lintian ищет и конструкции bash построчно, не различая тела heredoc: «[[» в
// строке скрипта вне кавычек — possible-bashism-in-maintainer-script, отказ
// make lint/deb. Таблица TOML файла портала, которую пишет postinst, поэтому
// печатается строкой в кавычках. Строки комментариев lintian пропускает, а
// строки в кавычках вырезает до проверки — так же здесь.
func TestNoScriptLineLooksLikeABashTestToLintian(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	single := regexp.MustCompile(`'[^']*'`)
	double := regexp.MustCompile(`"(?:\\.|[^"\\])*"`)

	for _, name := range maintainerScripts {
		for i, line := range strings.Split(string(readTree(t, dest, name)), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			bare := double.ReplaceAllString(single.ReplaceAllString(line, "''"), `""`)
			if strings.Contains(bare, "[[") {
				assert.Failf(t, "строка похожа на «[[» bash", "%s:%d: %s", name, i+1, line)
			}
		}
	}
}
