package packaging

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ciLocal запускает scripts/ci-local.sh на подменном ci.yml: скрипт читает
// workflow из корня своего дерева, поэтому копия скрипта кладётся в
// временный корень рядом с ним.
func ciLocal(t *testing.T, workflow string, job string) (string, error) {
	t.Helper()
	root := t.TempDir()
	body, err := os.ReadFile(filepath.Join("..", "..", "scripts", "ci-local.sh"))
	require.NoErrorf(t, err, "scripts/ci-local.sh обязан читаться")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "scripts"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".github", "workflows"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "scripts", "ci-local.sh"), body, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".github", "workflows", "ci.yml"), []byte(workflow), 0o644))

	cmd := exec.Command("bash", filepath.Join(root, "scripts", "ci-local.sh"), job)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	return string(out), err
}

const ciHead = "name: ci\non: push\njobs:\n"

// Шаг в форме, которой разбор не знает, не нашёлся бы вовсе, и job прошёл бы
// зелёным, не исполнив его (отложенное шага 25): многострочный «run: |»,
// «- run:» без name, переменная окружения с многострочным значением, job без
// шагов — отказ с объяснением, а не пустой прогон.
func TestCILocalRefusesWhatItCannotParse(t *testing.T) {
	for _, tc := range []struct{ name, job, says string }{
		{"многострочный run", "  j:\n    runs-on: x\n    steps:\n      - name: a\n        run: |\n          echo один\n", "не в форме «        run: команда»"},
		{"run без name", "  j:\n    runs-on: x\n    steps:\n      - run: echo один\n", "не в форме «        run: команда»"},
		{"ни одного шага", "  j:\n    runs-on: x\n    steps:\n      - uses: actions/checkout@v4\n", "ни одного шага run:"},
		{"многострочное значение env", "  j:\n    runs-on: x\n    env:\n      A: >-\n        b\n    steps:\n      - name: a\n        run: echo один\n", "не в форме «ключ: значение»"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := ciLocal(t, ciHead+tc.job, "j")

			require.Errorf(t, err, "ci-local обязан отказать:\n%s", out)
			assert.Containsf(t, out, tc.says, "отказ обязан объяснить, что не разобрано:\n%s", out)
			assert.NotContainsf(t, out, "все job'ы зелёные", "отказавший job не объявляется зелёным:\n%s", out)
		})
	}
}

// Положительный случай: каждый шаг исполняется по порядку, с окружением job'а.
func TestCILocalRunsEveryStepWithJobEnvironment(t *testing.T) {
	job := "  j:\n    runs-on: x\n    env:\n      WORD: слово\n    steps:\n      - uses: actions/checkout@v4\n" +
		"      - name: a\n        run: echo \"первый $WORD\"\n      - name: b\n        run: echo второй\n"

	out, err := ciLocal(t, ciHead+job, "j")

	require.NoErrorf(t, err, "ci-local обязан пройти:\n%s", out)
	first, second := strings.Index(out, "первый слово"), strings.Index(out, "второй\n")
	assert.Truef(t, first >= 0 && second > first, "шаги исполняются по порядку и с окружением job'а:\n%s", out)
	assert.Containsf(t, out, "все job'ы зелёные: j", "итог прогона:\n%s", out)
}

// scripts/ci-local.sh без аргументов повторяет каждый job ci.yml: job,
// заведённый в workflow и забытый в списке скрипта, локально не гонялся бы
// вовсе, а рецензия шага видела бы «все job'ы зелёные».
func TestCILocalRunsEveryJobOfCIByDefault(t *testing.T) {
	workflow, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	require.NoErrorf(t, err, ".github/workflows/ci.yml обязан читаться")
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "ci-local.sh"))
	require.NoErrorf(t, err, "scripts/ci-local.sh обязан читаться")

	var inCI []string
	inJobs := false
	for _, line := range strings.Split(string(workflow), "\n") {
		switch {
		case line == "jobs:":
			inJobs = true
		case inJobs && strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") && strings.HasSuffix(line, ":") && !strings.HasPrefix(line, "  #"):
			inCI = append(inCI, strings.TrimSuffix(strings.TrimSpace(line), ":"))
		}
	}
	require.NotEmptyf(t, inCI, "в ci.yml не найдено ни одного job'а")

	var byDefault []string
	for _, line := range strings.Split(string(script), "\n") {
		if rest, ok := strings.CutPrefix(line, "[ ${#jobs[@]} -gt 0 ] || jobs=("); ok {
			byDefault = strings.Fields(strings.TrimSuffix(rest, ")"))
		}
	}
	require.NotEmptyf(t, byDefault, "в ci-local.sh не найден список job'ов по умолчанию")
	assert.ElementsMatchf(t, inCI, byDefault, "ci-local.sh без аргументов обязан повторять ровно job'ы ci.yml")
}
