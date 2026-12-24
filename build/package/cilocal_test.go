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

// Скрипт ищет workflow относительно своего корня.
func ciLocal(t *testing.T, workflow string, job string) (string, error) {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "scripts"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".github", "workflows"), 0o755))
	for _, name := range []string{"ci-local.sh", "dev-docker.sh"} {
		body, err := os.ReadFile(filepath.Join("..", "..", "scripts", name))
		require.NoErrorf(t, err, "scripts/%s обязан читаться", name)
		require.NoError(t, os.WriteFile(filepath.Join(root, "scripts", name), body, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, ".github", "workflows", "ci.yml"), []byte(workflow), 0o644))

	cmd := exec.Command("bash", filepath.Join(root, "scripts", "ci-local.sh"), job)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	return string(out), err
}

const ciHead = "name: ci\non: push\njobs:\n"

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

func TestCILocalRunsEveryStepWithJobEnvironment(t *testing.T) {
	job := "  j:\n    runs-on: x\n    env:\n      WORD: слово\n    steps:\n      - uses: actions/checkout@v4\n" +
		"      - name: a\n        run: echo \"первый $WORD\"\n      - name: b\n        run: echo второй\n"

	out, err := ciLocal(t, ciHead+job, "j")

	require.NoErrorf(t, err, "ci-local обязан пройти:\n%s", out)
	first, second := strings.Index(out, "первый слово"), strings.Index(out, "второй\n")
	assert.Truef(t, first >= 0 && second > first, "шаги исполняются по порядку и с окружением job'а:\n%s", out)
	assert.Containsf(t, out, "все job'ы зелёные: j", "итог прогона:\n%s", out)
}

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

const ciServiceJob = ciHead + `  j:
    runs-on: x
    services:
      first:
        image: fixture:first
      second:
        image: fixture:second
    steps:
      - name: a
        run: printf 'STEP-%s\n' EXECUTED
`

func ciDocker(t *testing.T, failure string) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "docker.log")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CI_DOCKER_LOG", log)
	t.Setenv("CI_DOCKER_FAILURE", failure)
	body := `#!/usr/bin/env bash
printf '%s\n' "$*" >>"$CI_DOCKER_LOG"
case "$1" in
  create|run)
    if [ "$1 ${@: -1} $CI_DOCKER_FAILURE" = 'run fixture:second start' ]; then exit 31; fi
    printf 'id-%s\n' "${@: -1}" | sed 's/fixture://'
    ;;
  start)
    if [ "$2 $CI_DOCKER_FAILURE" = 'id-second start' ]; then exit 31; fi
    ;;
  rm)
    if [ "$3 $CI_DOCKER_FAILURE" = 'id-first cleanup' ]; then exit 32; fi
    ;;
  *) exit 99 ;;
esac
`
	require.NoErrorf(t, os.WriteFile(filepath.Join(dir, "docker"), []byte(body), 0o755),
		"подменный Docker обязан записываться")
	return log
}

func ciDockerRemovals(t *testing.T, log string) []string {
	t.Helper()
	body, err := os.ReadFile(log)
	require.NoErrorf(t, err, "журнал вызовов Docker обязан читаться")
	var removals []string
	for call := range strings.SplitSeq(string(body), "\n") {
		if strings.HasPrefix(call, "rm ") {
			removals = append(removals, call)
		}
	}
	return removals
}

func TestCILocalCleansUpAfterFailedStart(t *testing.T) {
	log := ciDocker(t, "start")

	out, err := ciLocal(t, ciServiceJob, "j")

	var exit *exec.ExitError
	require.ErrorAsf(t, err, &exit, "отказ старта контейнера обязан прервать job:\n%s", out)
	assert.Equalf(t, 31, exit.ExitCode(), "отказ старта обязан сохранить первичный код:\n%s", out)
	assert.NotContainsf(t, out, "STEP-EXECUTED", "после отказа старта шаг job не исполняется:\n%s", out)
	assert.ElementsMatchf(t, []string{"rm -fv id-first", "rm -fv id-second"}, ciDockerRemovals(t, log),
		"снимаются оба созданных контейнера только по ID")
}

func TestCILocalReportsCleanupFailure(t *testing.T) {
	log := ciDocker(t, "cleanup")

	out, err := ciLocal(t, ciServiceJob, "j")

	require.Errorf(t, err, "отказ уборки обязан сделать иначе успешную job красной:\n%s", out)
	assert.Containsf(t, out, "STEP-EXECUTED", "перед отказом уборки шаг job обязан пройти:\n%s", out)
	assert.Containsf(t, out, "id-first", "отказ уборки обязан назвать ID контейнера:\n%s", out)
	assert.NotContainsf(t, out, "все job'ы зелёные", "после отказа уборки общий успех не объявляется:\n%s", out)
	removals := ciDockerRemovals(t, log)
	require.GreaterOrEqualf(t, len(removals), 2, "отказ первого удаления не отменяет второго: %v", removals)
	assert.Equalf(t, []string{"rm -fv id-first", "rm -fv id-second"}, removals[:2],
		"после отказа первого удаления снимается второй контейнер")
}
