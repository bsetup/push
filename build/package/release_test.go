package packaging

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// releaseRepo — временный репозиторий git с рабочими копиями Makefile,
// scripts/release.sh и скрипта сборки пакета (из него берётся версия dpkg),
// закоммиченными одним коммитом. Клон настоящего
// репозитория здесь не годится: он взял бы закоммиченные файлы, а не те, что
// сейчас правятся, и тест проверял бы вчерашний Makefile. Глобальная
// конфигурация git отрезана (HOME — пустой каталог): глобальный excludesfile
// или подпись коммитов разработчика меняли бы то, что считается грязным
// деревом.
func releaseRepo(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	for _, f := range []string{
		"Makefile",
		filepath.Join("scripts", "release.sh"),
		filepath.Join("build", "package", "deb", "build.sh"),
		filepath.Join("build", "package", "deb", "stage.sh"),
	} {
		body, err := os.ReadFile(filepath.Join("..", "..", f))
		require.NoErrorf(t, err, "файл репозитория %s", f)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(f)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, f), body, 0o644))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "THIRD_PARTY_LICENSES"), []byte("лицензии\n"), 0o644))

	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "выпуск")
	return dir
}

func gitEnv(t *testing.T) []string {
	t.Helper()
	return append(os.Environ(),
		"HOME="+t.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.org",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.org",
	)
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv(t)
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "git %s:\n%s", strings.Join(args, " "), out)
}

// makeRelease запускает make release в репозитории и возвращает вывод и
// ошибку. Сборка до отказа дойти не должна: каталог dist после отказа
// обязан отсутствовать.
func makeRelease(t *testing.T, dir string) (string, error) {
	t.Helper()
	cmd := exec.Command("make", "--no-print-directory", "release")
	cmd.Dir = dir
	cmd.Env = gitEnv(t)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func releaseVersion(t *testing.T, dir string, env ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", filepath.Join("scripts", "release.sh"), "version")
	cmd.Dir = dir
	cmd.Env = append(gitEnv(t), env...)
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(exit.Stderr), err
	}
	return strings.TrimSpace(string(out)), err
}

// Отказ проверяется входом make release, а не только скриптом: цель, начавшая
// сборку раньше проверки, оставила бы в dist/ артефакты без версии.
// И кодом выхода, и текстом: «упало где-то в сборке» — не то же, что «отказано
// с объяснением».
func TestReleaseRefusesWithoutVersionTag(t *testing.T) {
	dir := releaseRepo(t)

	out, err := makeRelease(t, dir)

	require.Errorf(t, err, "make release без тега обязан отказать, вывод:\n%s", out)
	assert.Containsf(t, out, "нет тега vX.Y.Z", "отказ обязан назвать причину — тег, вывод:\n%s", out)
	assert.NoDirExistsf(t, filepath.Join(dir, "dist"), "до проверки версии сборка не начинается")
}

func TestReleaseRefusesDirtyTree(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dirty func(t *testing.T, dir string)
	}{
		{"правка отслеживаемого файла", func(t *testing.T, dir string) {
			f, err := os.OpenFile(filepath.Join(dir, "Makefile"), os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = f.WriteString("\n# правка\n")
			require.NoError(t, err)
			require.NoError(t, f.Close())
		}},
		// Неотслеживаемый файл попадает в контекст сборки образа (COPY . .) —
		// в выпуск уехало бы то, чего нет в теге.
		{"неотслеживаемый файл", func(t *testing.T, dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "stray.go"), []byte("package main\n"), 0o644))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := releaseRepo(t)
			git(t, dir, "tag", "v1.0.0-rc.1")
			tc.dirty(t, dir)

			out, err := makeRelease(t, dir)

			require.Errorf(t, err, "make release на грязном дереве обязан отказать, вывод:\n%s", out)
			assert.Containsf(t, out, "дерево не чистое", "отказ обязан назвать причину, вывод:\n%s", out)
			assert.NoDirExistsf(t, filepath.Join(dir, "dist"), "до проверки дерева сборка не начинается")
		})
	}
}

func TestReleaseVersionIsTheTagWithoutV(t *testing.T) {
	for _, tag := range []string{"v1.0.0-rc.1", "v1.0.0", "v12.30.4-beta.2"} {
		t.Run(tag, func(t *testing.T) {
			dir := releaseRepo(t)
			git(t, dir, "tag", "-a", tag, "-m", tag)

			got, err := releaseVersion(t, dir)

			require.NoErrorf(t, err, "версия выпуска на теге %s: %s", tag, got)
			assert.Equalf(t, strings.TrimPrefix(tag, "v"), got, "версия выпуска — тег без «v»")
		})
	}
}

func TestReleaseRefusesMalformedOrAmbiguousTag(t *testing.T) {
	for _, tc := range []struct {
		name, says string
		tags       []string
	}{
		{"тег без «v»", "нет тега vX.Y.Z", []string{"1.0.0"}},
		{"две части версии", "не вида vX.Y.Z", []string{"v1.0"}},
		{"ведущий ноль", "не вида vX.Y.Z", []string{"v1.01.0"}},
		{"метаданные сборки", "не вида vX.Y.Z", []string{"v1.0.0+build.1"}},
		{"два тега версии без RELEASE_TAG", "RELEASE_TAG", []string{"v1.0.0-rc.1", "v1.0.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := releaseRepo(t)
			for _, tag := range tc.tags {
				git(t, dir, "tag", tag)
			}

			got, err := releaseVersion(t, dir)

			require.Errorf(t, err, "тег %v обязан быть отвергнут, вышло %q", tc.tags, got)
			assert.Containsf(t, got, tc.says, "отказ обязан назвать причину")
		})
	}
}

// Пререлиз с цифры (v1.0.0-1) даёт версию dpkg 1.0.0-1-1~bookworm1, а она
// старше выпуска 1.0.0-1~bookworm1: апгрейд с выпуска на «кандидата» прошёл
// бы как обновление. Пререлиз обязан начинаться с буквы — rc, beta, alpha.
func TestReleaseRefusesPrereleaseStartingWithADigit(t *testing.T) {
	dir := releaseRepo(t)
	git(t, dir, "tag", "v1.0.0-1")

	got, err := releaseVersion(t, dir)

	require.Errorf(t, err, "тег v1.0.0-1 обязан быть отвергнут, вышло %q", got)
	assert.Containsf(t, got, "пререлиз", "отказ обязан назвать пререлиз причиной: %s", got)
	assert.Containsf(t, got, "с буквы", "отказ обязан сказать, каким пререлиз бывает: %s", got)
}

// Кандидату ставят тег v1.0.0-rc.1, а после приёмки без правок — v1.0.0 на тот
// же коммит. Тег выпуска тогда выбирается явно — RELEASE_TAG (в CI —
// GITHUB_REF_NAME), и он обязан стоять на HEAD.
func TestReleaseTagIsChosenExplicitlyAmongSeveral(t *testing.T) {
	dir := releaseRepo(t)
	git(t, dir, "tag", "-a", "v1.0.0-rc.1", "-m", "кандидат")
	git(t, dir, "tag", "-a", "v1.0.0", "-m", "выпуск")

	for tag, want := range map[string]string{"v1.0.0-rc.1": "1.0.0-rc.1", "v1.0.0": "1.0.0"} {
		got, err := releaseVersion(t, dir, "RELEASE_TAG="+tag)

		require.NoErrorf(t, err, "RELEASE_TAG=%s: %s", tag, got)
		assert.Equalf(t, want, got, "версия выпуска — выбранный тег без «v»")
	}
}

func TestReleaseRefusesChosenTagNotOnHead(t *testing.T) {
	dir := releaseRepo(t)
	git(t, dir, "tag", "v1.0.0-rc.1")
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "правка после кандидата")
	git(t, dir, "tag", "v1.0.0")

	for _, tag := range []string{"v1.0.0-rc.1", "v2.0.0"} {
		got, err := releaseVersion(t, dir, "RELEASE_TAG="+tag)

		require.Errorf(t, err, "RELEASE_TAG=%s не на HEAD обязан быть отвергнут, вышло %q", tag, got)
		assert.Containsf(t, got, "не стоит на HEAD", "отказ обязан назвать причину: %s", got)
	}
}

// В связанном рабочем дереве (git worktree) .git — файл, и cyclonedx-gomod,
// читающий репозиторий сам (go-git), отказывает «git: object not found» уже
// после сборки бинарей и пакетов (это показала приёмка). Отказ — до сборки и с
// ссылкой на то, где собирать выпуск.
func TestReleaseRefusesLinkedWorktree(t *testing.T) {
	dir := releaseRepo(t)
	git(t, dir, "tag", "v1.0.0-rc.1")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, dir, "worktree", "add", "-q", "--detach", wt, "v1.0.0-rc.1")

	out, err := makeRelease(t, wt)

	require.Errorf(t, err, "make release в связанном рабочем дереве обязан отказать, вывод:\n%s", out)
	assert.Containsf(t, out, "git worktree", "отказ обязан назвать причину — связанное рабочее дерево, вывод:\n%s", out)
	assert.Containsf(t, out, "development.md §10", "отказ обязан сказать, где собирать выпуск, вывод:\n%s", out)
	assert.NoDirExistsf(t, filepath.Join(wt, "dist"), "до проверки рабочего дерева сборка не начинается")
}
