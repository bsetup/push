package packaging

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unitEnvironment и unitUser — окружение и пользователь юнита: с ними проверка
// конфигурации видит то же, что юнит на старте. Окружение — EnvironmentFile
// юнита (необязательный, как в юните). Под пользователем юнита conffile (0640
// root:bsetup-pushd), каталоги conf.d и tenants.d (2750) и пара TLS читаются
// теми же правами, что у ExecStartPre.
const (
	unitEnvironment = "EnvironmentFile=-/etc/default/bsetup-pushd"
	unitUser        = "User=bsetup-pushd"
	// checkCollect — временный юнит проверки выгружается и после отказа: без
	// него отвергнувшая проверка остаётся юнитом в failed, и
	// systemctl is-system-running отвечает degraded до перезагрузки.
	checkCollect = "--collect"
)

// Проверка конфигурации на машине с пакетом идёт с окружением и пользователем
// юнита: переменные BSPUSH_* администратор держит в /etc/default/bsetup-pushd,
// файлы порталов открыты только группе сервиса, а голый «bsetup-pushd config»
// в оболочке администратора не видит первого и проверяет второе правами root.
// Окружение пишется с «-»: файла /etc/default пакет не ставит, и без «-»
// systemd-run отказал бы там, где юнит стартует. Каждое предложение запустить
// config в пакетном контексте несёт окружение, пользователя юнита и --collect.
// ExecStartPre получает окружение от systemd. Без пакета источники окружения
// другие, поэтому страницы запуска без пакета проверяются отдельно.
func TestConfigCheckInstructionsCarryTheUnitEnvironment(t *testing.T) {
	const root = "../../docs/deployment"
	cliChecked := false
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || filepath.Ext(path) != ".md" {
			return nil
		}
		name, err := filepath.Rel("../../docs", path)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		switch name {
		case "deployment/quickstart.md", "deployment/binary.md", "deployment/docker.md", "deployment/compose-ha.md":
			return nil
		}
		found := checkConfigInstructions(t, name, readDoc(t, name))
		if name == "deployment/cli.md" {
			cliChecked = true
			assert.Equalf(t, 1, found, "%s должен содержать одну команду проверки конфигурации", name)
		}
		return nil
	})
	require.NoErrorf(t, err, "обход %s", root)
	assert.Truef(t, cliChecked, "не найдена обязательная страница deployment/cli.md")

	for _, path := range []string{filepath.Join("deb", "postinst"), conffileSource} {
		body, err := os.ReadFile(path)
		require.NoErrorf(t, err, "build/package/%s", path)
		found := checkConfigInstructions(t, "build/package/"+path, string(body))
		assert.Positivef(t, found, "%s обязан предлагать проверку конфигурации без запуска", path)
	}
}

// Пресеты и образцы уезжают в пакет в /usr/share/bsetup-pushd/examples/ и
// копируются администратором целиком — вместе с комментарием, который
// советовал бы голый «bsetup-pushd config». Проверяются и файлы репозитория,
// и то, что из них легло в дерево пакета.
func TestPresetConfigCheckInstructionsCarryTheUnitEnvironment(t *testing.T) {
	presets, err := filepath.Glob(filepath.Join("..", "..", "configs", "*.toml"))
	require.NoError(t, err)
	var checked int
	for _, path := range presets {
		if filepath.Base(path) == "dev.toml" {
			continue // конфигурация разработки в поставку не входит
		}
		body, readErr := os.ReadFile(path)
		require.NoErrorf(t, readErr, "пресет %s", path)
		checkConfigInstructions(t, "configs/"+filepath.Base(path), string(body))
		checked++
	}
	for _, name := range samples(t) {
		checkConfigInstructions(t, "configs/"+name, readSample(t, name))
		checked++
	}
	assert.GreaterOrEqualf(t, checked, 5, "пресетов и образцов найдено %d", checked)

	dest := stage(t, "bookworm", "amd64")
	examples, err := filepath.Glob(filepath.Join(dest, "usr", "share", "bsetup-pushd", "examples", "*.toml"))
	require.NoError(t, err)
	nested, err := filepath.Glob(filepath.Join(dest, "usr", "share", "bsetup-pushd", "examples", "*", "*.toml"))
	require.NoError(t, err)
	examples = append(examples, nested...)
	require.NotEmptyf(t, examples, "в дереве пакета нет пресетов examples/")
	for _, path := range examples {
		body, readErr := os.ReadFile(path)
		require.NoError(t, readErr)
		checkConfigInstructions(t, "examples/"+filepath.Base(path), string(body))
	}
}

// checkConfigInstructions — каждое «pushd config» текста несёт окружение,
// пользователя юнита и --collect в той же строке, строкой выше или в строках,
// продолженных обратной косой чертой; возвращает, сколько таких предложений
// нашлось.
func checkConfigInstructions(t *testing.T, name, body string) int {
	t.Helper()
	lines := strings.Split(body, "\n")
	found := 0
	for i, line := range lines {
		if !strings.Contains(line, "pushd config") || strings.Contains(line, "ExecStartPre=") {
			continue
		}
		found++
		context := line
		for j := i - 1; j >= 0; j-- {
			context = lines[j] + "\n" + context
			if j == 0 || !strings.HasSuffix(strings.TrimSpace(lines[j-1]), `\`) {
				break
			}
		}
		for _, want := range []string{unitEnvironment, unitUser, checkCollect} {
			assert.Containsf(t, context, want,
				"%s:%d предлагает проверить конфигурацию не так, как её проверит юнит (нет %s):\n%s", name, i+1, want, context)
		}
	}
	return found
}
