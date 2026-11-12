package packaging

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// workflowFiles — все workflow-файлы GitHub Actions проекта.
var workflowFiles = []string{"ci.yml", "nightly.yml", "release.yml"}

func readWorkflow(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
	require.NoErrorf(t, err, ".github/workflows/%s", name)
	return string(body)
}

// jobBlock — строки одного job'а: от «  job:» до следующего ключа того же
// уровня.
func jobBlock(t *testing.T, workflow, job string) []string {
	t.Helper()
	var block []string
	inside := false
	for _, line := range strings.Split(workflow, "\n") {
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") && strings.HasSuffix(line, ":") {
			inside = strings.TrimSpace(line) == job+":"
			continue
		}
		if inside {
			block = append(block, line)
		}
	}
	require.NotEmptyf(t, block, "в workflow нет job'а %s", job)
	return block
}

// jobRuns — однострочные команды шагов run: одного job'а в порядке
// объявления (форма, которую повторяет scripts/ci-local.sh).
func jobRuns(t *testing.T, workflow, job string) []string {
	t.Helper()
	var runs []string
	for _, line := range jobBlock(t, workflow, job) {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "run: "); ok {
			runs = append(runs, rest)
		}
	}
	return runs
}

// makeVariable — значение переменной Makefile (одна строка).
func makeVariable(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	require.NoErrorf(t, err, "Makefile обязан читаться")
	m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + `\s*[:?]?=\s*(.*)$`).FindStringSubmatch(string(body))
	require.NotNilf(t, m, "в Makefile нет переменной %s", name)
	return m[1]
}

// Финальная проверка, Ф-В5: база образа несла ca-certificates с DSA-6572-1, а
// гейт trivy с порогом HIGH,CRITICAL её не видел — у записи степень UNKNOWN.
// Пакеты базы сканируются без порога: ночью — образ рабочего дерева, при
// выпуске — каждая платформа архива. Исправленная уязвимость базы — красный
// прогон и повод поднять digest.
func TestImageBaseIsScannedWithoutSeverityThreshold(t *testing.T) {
	base := makeVariable(t, "TRIVY_BASE")
	assert.NotContainsf(t, base, "--severity", "скан базы без порога по степени: %s", base)
	for _, flag := range []string{"--ignore-unfixed", "--exit-code 1", "--pkg-types os"} {
		assert.Containsf(t, base, flag, "скан базы: %s — %s", flag, base)
	}

	nightly := jobRuns(t, readWorkflow(t, "nightly.yml"), "image")
	assert.Equalf(t, []string{"make package/docker", "make scan/base"}, nightly,
		"ночной job image собирает образ и сканирует пакеты базы без порога")

	release := strings.Join(jobBlock(t, readWorkflow(t, "release.yml"), "release"), "\n")
	assert.Containsf(t, release, "make scan/oci/base", "выпуск не выходит с исправленной уязвимостью базы")
}

// Финальная проверка, Ф-М10: токен checkout не остаётся в .git/config на время
// сборки — job'ам после checkout git с правами не нужен.
func TestCheckoutKeepsNoCredentials(t *testing.T) {
	for _, name := range workflowFiles {
		lines := strings.Split(readWorkflow(t, name), "\n")
		var checkouts int
		for i, line := range lines {
			if !strings.Contains(line, "uses: actions/checkout@") {
				continue
			}
			checkouts++
			indent := len(line) - len(strings.TrimLeft(line, " -"))
			var persist bool
			for _, next := range lines[i+1:] {
				trimmed := strings.TrimLeft(next, " ")
				if trimmed == "" || len(next)-len(trimmed) < indent || strings.HasPrefix(trimmed, "- ") {
					break
				}
				if trimmed == "persist-credentials: false" {
					persist = true
				}
			}
			assert.Truef(t, persist, "%s:%d: actions/checkout без persist-credentials: false", name, i+1)
		}
		assert.Positivef(t, checkouts, "%s без единого checkout — разбор сломан", name)
	}
}

// Финальная проверка, Ф-М10: образы сервисов закреплены по digest — тег
// redis:7 плавает, и прогон одного коммита шёл бы на разных сборках СУБД. Тот
// же образ назван в реестре зависимостей дословно, вместе с digest;
// scripts/ci-local.sh читает образ из самого workflow.
func TestServiceImagesArePinnedByDigest(t *testing.T) {
	deps, err := os.ReadFile(filepath.Join("..", "..", "docs", "dependencies.md"))
	require.NoErrorf(t, err, "docs/dependencies.md обязан читаться")
	pinned := regexp.MustCompile(`^\S+:\S+@sha256:[0-9a-f]{64}$`)

	var images int
	for _, name := range workflowFiles {
		for i, line := range strings.Split(readWorkflow(t, name), "\n") {
			image, ok := strings.CutPrefix(strings.TrimSpace(line), "image: ")
			if !ok {
				continue
			}
			images++
			assert.Truef(t, pinned.MatchString(image), "%s:%d: образ сервиса не закреплён по digest: %s", name, i+1, image)
			assert.Containsf(t, string(deps), "`"+image+"`",
				"%s:%d: образ %s не назван в docs/dependencies.md дословно, с digest", name, i+1, image)
		}
	}
	assert.Positivef(t, images, "в workflow не найдено ни одного образа сервиса — разбор сломан")
}

// Финальная проверка, подозрение П10-2: образ уходил в ghcr.io под тегом
// версии раньше черновика GitHub Release, и упавший после этого job оставлял
// опубликованный образ без выпуска. Порядок — черновик, образ версии,
// публикация черновика, latest.
func TestReleasePublishesTheImageAfterTheDraft(t *testing.T) {
	body := strings.Join(jobBlock(t, readWorkflow(t, "release.yml"), "release"), "\n")

	steps := []struct{ what, marker string }{
		{"черновик GitHub Release", "--draft --verify-tag"},
		{"образ под тегом версии", `"docker://$image:$version"`},
		{"публикация черновика", "--draft=false"},
		{"тег latest", `"docker://$image:latest"`},
	}
	previous, previousWhat := -1, "начало job'а"
	for _, step := range steps {
		at := strings.Index(body, step.marker)
		require.GreaterOrEqualf(t, at, 0, "в release.yml нет шага «%s» (%s)", step.what, step.marker)
		assert.Greaterf(t, at, previous, "шаг «%s» обязан идти после шага «%s»", step.what, previousWhat)
		previous, previousWhat = at, step.what
	}
}
