package packaging

import (
	"io/fs"
	"os/exec"
	"regexp"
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

// В контейнере или chroot systemd нет вовсе, а установка пакета обязана
// проходить: dpkg -i там делают при сборке образов.
func TestMaintainerScriptsCallSystemctlOnlyWhenSystemdIsRunning(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	for _, name := range maintainerScripts {
		for _, line := range strings.Split(commands(string(readTree(t, dest, name))), "\n") {
			if !strings.Contains(line, "systemctl") && !strings.Contains(line, "deb-systemd-") {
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

// П10-08: запуском и остановкой юнита maintainer-скрипты управляют через
// deb-systemd-invoke из init-system-helpers — он уважает policy-rc.d, а пакет
// в bookworm и trixie Essential: yes, зависимость сверх passwd не нужна.
// systemctl остаётся для daemon-reload и для disable: deb-systemd-helper
// снимает только ссылки, которые завёл сам, а юнит включает администратор
// (ADR-0031).
func TestMaintainerScriptsStartAndStopThroughDebSystemdInvoke(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	for _, name := range maintainerScripts {
		for _, line := range strings.Split(commands(string(readTree(t, dest, name))), "\n") {
			if !strings.Contains(line, "systemctl") {
				continue
			}
			assert.Truef(t, strings.Contains(line, "systemctl daemon-reload") || strings.Contains(line, "systemctl disable"),
				"%s зовёт systemctl не для daemon-reload и disable — запуск и остановка идут через deb-systemd-invoke: %s",
				name, strings.TrimSpace(line))
		}
	}
	postinst := commands(string(readTree(t, dest, "/DEBIAN/postinst")))
	assert.Containsf(t, postinst, "deb-systemd-invoke try-restart", "апгрейд подхватывает бинарь через deb-systemd-invoke")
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
