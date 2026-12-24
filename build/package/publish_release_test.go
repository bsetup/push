package packaging

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	publishStep    = "- name: Публикация выпуска"
	stateStep      = "- id: release_state"
	fixtureRC      = "v1.0.0-rc.1"
	fixtureToken   = "LOCAL-FIXTURE-TOKEN"
	fixtureIndex   = "{\"schemaVersion\":2,\"manifests\":[{\"platform\":{\"architecture\":\"amd64\"}},{\"platform\":{\"architecture\":\"arm64\"}}]}\n\n"
	fixtureArchive = "bsetup-pushd-oci.tar"
)

func TestPublishRelease(t *testing.T) {
	t.Run("index accessible but anonymous layers unavailable", func(t *testing.T) {
		f := newPublishFixture(t, fixtureRC)
		f.build(t)
		f.write(t, ".github/release-notes/"+fixtureRC+".md", "Заметки для пилота\n")
		f.write(t, "remote/layers-error", "")

		out, err := f.run(t, publishStep)

		assert.NotContainsf(t, f.log(t), "gh release edit", "нельзя публиковать недоступный образ:\n%s", f.log(t))
		require.Errorf(t, err, "недоступная анонимно загрузка слоёв обязана остановить выпуск:\n%s", out)
		require.FileExistsf(t, filepath.Join(f.dir, "remote/draft"), "выпуск должен остаться черновиком")
		f.assertWrites(t, "create", "version")
		assert.Containsf(t, out, "Package settings → Public", "отказ объясняет, как открыть образ:\n%s", out)
		assert.Containsf(t, f.log(t), "--generate-notes --prerelease --notes-file .github/release-notes/"+fixtureRC+".md",
			"для нового RC ручные и сгенерированные заметки добавляются вместе")

		f.write(t, "remote/notes", "Исправлено владельцем черновика\n")
		require.NoError(t, os.Remove(filepath.Join(f.dir, "remote/layers-error")))
		f.write(t, "remote/log", "")
		f.assertMode(t, "build")
		out, err = f.run(t, publishStep)
		require.NoErrorf(t, err, "после открытия пакета черновик публикуется:\n%s", out)
		f.assertWrites(t, "upload", "edit")
		f.assertOrder(t, "gh release upload", "--clobber", "--src-no-creds", "gh release edit")
		assert.Containsf(t, f.log(t), "--draft=false --prerelease=true --latest=false", "RC не становится latest")
		notes, err := os.ReadFile(filepath.Join(f.dir, "remote/notes"))
		require.NoError(t, err)
		assert.Equalf(t, "Исправлено владельцем черновика\n", string(notes), "заметки черновика не меняются")
	})

	t.Run("rejects unsafe drafts", testPublishDraftFailures)
	t.Run("orders stable releases numerically", testPublishStableOrder)
	t.Run("does not mutate published versions", testPublishClassifiesPublished)
	t.Run("repairs only the moving tag", testPublishRepairsLatest)
}

func testPublishDraftFailures(t *testing.T) {
	for _, tt := range []struct {
		name, file, body, diagnostic string
	}{
		{name: "extra asset", diagnostic: "extra.txt"},
		{name: "missing asset", diagnostic: "SHA256SUMS"},
		{name: "wrong digest", diagnostic: "sha256:bad"},
		{name: "empty digest", diagnostic: "SHA256SUMS"},
		{name: "pending asset", diagnostic: "starter"},
		{name: "asset list failure", file: "remote/assets-error", diagnostic: "asset list unavailable"},
		{name: "tag already occupied", file: "remote/version", body: "foreign index", diagnostic: fixtureRC},
		{
			name: "ambiguous registry failure", file: "remote/version.error",
			body:       "time=\"fixture\" level=fatal msg=\"Get https://registry/token: network error: manifest unknown\"\n",
			diagnostic: "network error",
		},
		{
			name: "anonymous pull changes raw index", file: "remote/pulled-index",
			body: strings.TrimRight(fixtureIndex, "\n"), diagnostic: fixtureRC,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newPublishFixture(t, fixtureRC)
			f.build(t)
			if tt.file != "" {
				f.write(t, tt.file, tt.body)
			} else {
				f.changeAssets(t, tt.name)
			}

			out, err := f.run(t, publishStep)

			require.Errorf(t, err, "%s должен остановить публикацию:\n%s", tt.name, out)
			assert.Containsf(t, out, tt.diagnostic, "отказ называет причину:\n%s", out)
			assert.FileExistsf(t, filepath.Join(f.dir, "remote/draft"), "выпуск должен остаться черновиком")
			if tt.file == "remote/pulled-index" {
				f.assertWrites(t, "create", "version")
			} else {
				f.assertWrites(t, "create")
			}
		})
	}

	for _, name := range []string{"SHA256SUMS", fixtureArchive} {
		t.Run("local set missing "+name, func(t *testing.T) {
			f := newPublishFixture(t, fixtureRC)
			f.build(t)
			dir := filepath.Join(f.dir, "dist/release", strings.TrimPrefix(f.tag, "v"))
			require.NoError(t, os.Remove(filepath.Join(dir, name)))
			out, err := f.run(t, publishStep)
			require.Errorf(t, err, "без %s выкладка не начинается:\n%s", name, out)
			assert.Containsf(t, out, name, "отказ называет отсутствующий файл:\n%s", out)
			f.assertWrites(t)
		})
	}
}

func testPublishStableOrder(t *testing.T) {
	for _, tt := range []struct {
		name, tag, page1, page2 string
		promote                 bool
	}{
		{name: "first stable", tag: "v1.0.0", promote: true},
		{
			name: "patch ten beats nine", tag: "v1.0.10",
			page1:   "v1.0.9\tfalse\tfalse\nv9.0.0-rc.2\tfalse\ttrue\nv9.0.0\ttrue\tfalse\nv99-lts\tfalse\tfalse\n",
			promote: true,
		},
		{name: "older tag sees the second page", tag: "v1.0.5",
			page1: "v1.0.4\tfalse\tfalse\n", page2: "v1.1.0\tfalse\tfalse\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newPublishFixture(t, tt.tag)
			f.build(t)
			f.write(t, "remote/releases/1", tt.page1)
			f.write(t, "remote/releases/2", tt.page2)

			f.assertMode(t, "build")
			out, err := f.run(t, publishStep)

			require.NoErrorf(t, err, "версия %s публикуется:\n%s", tt.tag, out)
			assert.Containsf(t, f.log(t), fmt.Sprintf("--draft=false --prerelease=false --latest=%t", tt.promote),
				"GitHub latest только у наибольшей стабильной версии")
			f.assertOrder(t, "gh release create", "/releases/42/assets?", "--authfile", "--src-no-creds", "gh release edit")
			if !tt.promote {
				f.assertWrites(t, "create", "version", "edit")
				assert.NotContainsf(t, f.log(t), "docker://ghcr.io/fixture/push:latest", "старый выпуск не трогает latest")
				return
			}
			f.assertWrites(t, "create", "version", "edit", "latest")
			f.assertOrder(t, "gh release edit", "repos/Fixture/Push/releases/latest",
				"--no-creds docker://ghcr.io/fixture/push:latest", "docker://ghcr.io/fixture/push@sha256:",
				"--no-creds docker://ghcr.io/fixture/push:latest")
		})
	}
}

func testPublishClassifiesPublished(t *testing.T) {
	for _, tt := range []struct {
		name, tag, releases, mode, diagnostic string
		listError                             bool
	}{
		{name: "published rc", tag: fixtureRC, releases: fixtureRC + "\tfalse\ttrue\n", mode: "skip"},
		{
			name: "published older stable", tag: "v1.0.0", mode: "skip",
			releases: "v1.0.0\tfalse\tfalse\nv1.0.1\tfalse\tfalse\n",
		},
		{name: "published rc with stable flag", tag: fixtureRC, releases: fixtureRC + "\tfalse\tfalse\n", diagnostic: "prerelease"},
		{name: "published stable with rc flag", tag: "v1.0.0", releases: "v1.0.0\tfalse\ttrue\n", diagnostic: "prerelease"},
		{name: "list failure despite partial results", tag: "v1.0.0", releases: "v1.0.1\tfalse\tfalse\n",
			listError: true, diagnostic: "release list unavailable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newPublishFixture(t, tt.tag)
			f.write(t, "remote/releases/1", tt.releases)
			if tt.listError {
				f.write(t, "remote/list-error", "")
			}
			if tt.mode == "" {
				for _, step := range []string{stateStep, publishStep} {
					out, err := f.run(t, step)
					require.Errorf(t, err, "%s обязан отказать:\n%s", step, out)
					assert.Containsf(t, out, tt.diagnostic, "отказ называет причину:\n%s", out)
				}
			} else {
				f.assertMode(t, tt.mode)
				out, err := f.run(t, publishStep)
				require.NoErrorf(t, err, "повтор опубликованного тега безопасно пропускается:\n%s", out)
				assert.Containsf(t, out, tt.tag, "в сообщении о пропуске назван тег:\n%s", out)
			}
			f.assertWrites(t)
			assert.NotContainsf(t, f.log(t), "skopeo ", "нет обращений к реестру без кандидата на выкладку")
		})
	}
}

func testPublishRepairsLatest(t *testing.T) {
	for _, tt := range []struct {
		name, file, body, diagnostic string
		writes                       []string
	}{
		{name: "repairs latest", writes: []string{"latest"}},
		{name: "repairs an older latest", file: "remote/latest", body: "old index", writes: []string{"latest"}},
		{name: "matching latest needs no write", file: "remote/latest", body: fixtureIndex},
		{name: "github latest disagrees", file: "remote/github-latest", body: "v1.0.0\n", diagnostic: "v1.0.0"},
		{name: "latest read fails closed", file: "remote/latest.error", body: "access denied: name unknown\n", diagnostic: "access denied"},
		{
			name: "post-write index differs", file: "remote/latest-after-copy", body: "foreign",
			diagnostic: ":latest", writes: []string{"latest"},
		},
		{name: "published OCI asset has no digest", file: "remote/archive-digest", diagnostic: "digest"},
		{name: "published OCI asset has two digests", file: "remote/archive-digest",
			body: strings.Repeat(fmt.Sprintf("sha256:%x\n", sha256.Sum256([]byte(fixtureIndex))), 2), diagnostic: "digest"},
		{name: "rejects an empty second digest", file: "remote/archive-digest",
			body: fmt.Sprintf("sha256:%x\n\n", sha256.Sum256([]byte(fixtureIndex))), diagnostic: "digest"},
		{name: "accepts uppercase digest digits", file: "remote/archive-digest",
			body: fmt.Sprintf("sha256:%X\n", sha256.Sum256([]byte(fixtureIndex))), writes: []string{"latest"}},
		{name: "published OCI asset has the wrong bytes", file: "remote/archive", body: "foreign", diagnostic: "SHA-256"},
		{name: "version tag differs", file: "remote/version", body: "foreign", diagnostic: "v1.1.0"},
		{name: "version tag not publicly readable", file: "remote/no-index", diagnostic: "unauthorized"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newPublishFixture(t, "v1.1.0")
			f.write(t, "remote/releases/1", "v1.1.0\tfalse\tfalse\n")
			f.write(t, "remote/github-latest", "v1.1.0\n")
			f.write(t, "remote/version", fixtureIndex)
			f.write(t, "remote/archive", fixtureIndex)
			f.write(t, "remote/archive-digest", fmt.Sprintf("sha256:%x\n", sha256.Sum256([]byte(fixtureIndex))))
			if tt.file != "" {
				f.write(t, tt.file, tt.body)
			}

			f.assertMode(t, "repair")
			out, err := f.run(t, publishStep)

			if tt.diagnostic != "" {
				require.Errorf(t, err, "%s должен остановить восстановление:\n%s", tt.name, out)
				assert.Containsf(t, out, tt.diagnostic, "отказ называет причину:\n%s", out)
			} else {
				require.NoErrorf(t, err, "восстановление не требует второго набора:\n%s", out)
				f.assertOrder(t, "gh release download v1.1.0 --pattern bsetup-pushd-oci.tar",
					"--no-creds docker://ghcr.io/fixture/push:1.1.0", "repos/Fixture/Push/releases/latest")
			}
			f.assertWrites(t, tt.writes...)
			assert.NoDirExistsf(t, filepath.Join(f.dir, "dist"), "восстановление не собирает новый набор")
			if tt.file == "remote/github-latest" {
				assert.Containsf(t, out, f.tag, "отказ сообщает и текущий тег:\n%s", out)
				assert.NotContainsf(t, f.log(t), "docker://ghcr.io/fixture/push:latest", "теги расходятся до обращения к latest")
			}
		})
	}
}

func (f publishFixture) changeAssets(t *testing.T, reason string) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(f.dir, "remote/assets"))
	require.NoError(t, err)
	const sums = "SHA256SUMS\tuploaded\t"
	before, after, found := strings.Cut(string(body), sums)
	require.Truef(t, found, "фикстура должна содержать SHA256SUMS")
	digest, tail, _ := strings.Cut(after, "\n")
	var asset string
	switch reason {
	case "extra asset":
		asset = sums + digest + "\nextra.txt\tuploaded\tsha256:feed\n"
	case "wrong digest":
		asset = sums + "sha256:bad\n"
	case "empty digest":
		asset = sums + "\n"
	case "pending asset":
		asset = "SHA256SUMS\tstarter\t" + digest + "\n"
	}
	f.write(t, "remote/assets", before+asset+tail)
}

func (f publishFixture) assertMode(t *testing.T, mode string) {
	t.Helper()
	out, err := f.run(t, stateStep)
	require.NoErrorf(t, err, "состояние выпуска %s:\n%s", f.tag, out)
	body, err := os.ReadFile(filepath.Join(f.dir, "github-output"))
	require.NoError(t, err)
	assert.Equalf(t, "mode="+mode+"\n", string(body), "выход шага состояния")
	if mode == "skip" {
		assert.Containsf(t, out, f.tag+" уже опубликован; изменений нет", "причина пропуска в журнале:\n%s", out)
	}
}

func (f publishFixture) assertWrites(t *testing.T, want ...string) {
	t.Helper()
	log := f.log(t)
	var writes []string
	for line := range strings.SplitSeq(log, "\n") {
		switch {
		case strings.HasPrefix(line, "gh release create "):
			writes = append(writes, "create")
		case strings.HasPrefix(line, "gh release upload "):
			writes = append(writes, "upload")
		case strings.HasPrefix(line, "gh release edit "):
			writes = append(writes, "edit")
		case strings.HasPrefix(line, "skopeo copy ") && strings.HasSuffix(line, " docker://ghcr.io/fixture/push:latest"):
			writes = append(writes, "latest")
		case strings.HasPrefix(line, "skopeo copy ") && strings.Contains(line, " docker://") &&
			!strings.Contains(line, " --src-no-creds "):
			writes = append(writes, "version")
		}
	}
	assert.Equalf(t, want, writes, "только ожидаемые записи:\n%s", log)
}

func (f publishFixture) assertOrder(t *testing.T, operations ...string) {
	t.Helper()
	log := f.log(t)
	remaining := log
	for _, op := range operations {
		_, after, ok := strings.Cut(remaining, op)
		require.Truef(t, ok, "нет операции %q в требуемом порядке:\n%s", op, log)
		remaining = after
	}
}

type publishFixture struct {
	dir string
	tag string
}

func newPublishFixture(t *testing.T, tag string) publishFixture {
	t.Helper()
	f := publishFixture{dir: t.TempDir(), tag: tag}
	bin := filepath.Join(f.dir, "bin")
	require.NoError(t, os.Mkdir(bin, 0o700))
	for _, name := range []string{"gh", "skopeo"} {
		body, err := os.ReadFile(filepath.Join("testdata", "publish-release", name))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), body, 0o700))
	}
	body, err := os.ReadFile(filepath.Join("..", "..", "scripts", "publish-release.sh"))
	require.NoError(t, err)
	f.write(t, "scripts/publish-release.sh", string(body))
	f.write(t, "remote/releases/1", "")
	f.write(t, "remote/log", "")
	require.NoError(t, os.Mkdir(filepath.Join(f.dir, "tmp"), 0o700))
	return f
}

func (f publishFixture) build(t *testing.T) {
	t.Helper()
	out := "dist/release/" + strings.TrimPrefix(f.tag, "v")
	var records strings.Builder
	for _, name := range []string{fixtureArchive, "SHA256SUMS", "bsetup-pushd-linux-amd64"} {
		body := name + "\n"
		if name == fixtureArchive {
			body = fixtureIndex
		}
		f.write(t, out+"/"+name, body)
		fmt.Fprintf(&records, "%s\tuploaded\tsha256:%x\n", name, sha256.Sum256([]byte(body)))
	}
	f.write(t, "remote/assets", records.String())
}

func (f publishFixture) write(t *testing.T, path, body string) {
	t.Helper()
	path = filepath.Join(f.dir, path)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
}

func (f publishFixture) log(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(f.dir, "remote", "log"))
	require.NoError(t, err)
	return string(body)
}

func (f publishFixture) run(t *testing.T, step string) (string, error) {
	t.Helper()
	found := false
	for _, line := range jobBlock(t, readWorkflow(t, "release.yml"), "release") {
		if strings.HasPrefix(line, "      - ") {
			found = strings.TrimSpace(line) == step
		}
		if !found {
			continue
		}
		if run, ok := strings.CutPrefix(strings.TrimSpace(line), "run: "); ok {
			return f.shell(t, run)
		}
	}
	t.Fatalf("в job release нет команды шага %s", step)
	return "", nil
}

func (f publishFixture) shell(t *testing.T, run string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", "-ec", run)
	cmd.Dir = f.dir
	cmd.Env = []string{
		"PATH=" + filepath.Join(f.dir, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + f.dir,
		"TMPDIR=" + filepath.Join(f.dir, "tmp"),
		"RELEASE_TAG=" + f.tag, "GH_REPO=Fixture/Push", "GH_TOKEN=" + fixtureToken, "GITHUB_ACTOR=fixture",
		"GITHUB_OUTPUT=" + filepath.Join(f.dir, "github-output"),
		fmt.Sprintf("FIXTURE_INDEX_DIGEST=%x", sha256.Sum256([]byte(fixtureIndex))),
	}
	out, err := cmd.CombinedOutput()
	assert.NotContainsf(t, string(out), fixtureToken, "токен не должен попадать в вывод")
	assert.NotContainsf(t, f.log(t), fixtureToken, "токен не должен попадать в аргументы команд")
	entries, readErr := os.ReadDir(filepath.Join(f.dir, "tmp"))
	require.NoError(t, readErr)
	assert.Emptyf(t, entries, "файл авторизации и временные данные должны быть удалены")
	return string(out), err
}
