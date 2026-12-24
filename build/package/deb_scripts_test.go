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

// Heredoc содержит инструкции оператору, а не исполняемые команды.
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

const systemdGuard = "[ -d /run/systemd/system ]"

// Ветка else проверки живого systemd не охраняет вызовы.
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

// Lintian проверяет строки heredoc как команды, включая инструкции оператору.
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

// Lintian видит [[ даже в heredoc, поэтому таблица TOML печатается в кавычках.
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
