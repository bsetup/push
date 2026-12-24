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

const (
	unitEnvironment = "EnvironmentFile=-/etc/default/bsetup-pushd"
	unitUser        = "User=bsetup-pushd"

	checkCollect = "--collect"
)

func TestConfigCheckInstructionsCarryTheUnitEnvironment(t *testing.T) {
	root := filepath.Join(publicDocsRoot, "deployment")
	cliChecked := false
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || filepath.Ext(path) != ".md" {
			return nil
		}
		name, err := filepath.Rel(publicDocsRoot, path)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		switch name {
		case "deployment/docker.md", "deployment/compose-ha.md":
			return nil
		}
		found := checkConfigInstructions(t, name, readPublicDoc(t, name))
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

func TestPresetConfigCheckInstructionsCarryTheUnitEnvironment(t *testing.T) {
	presets, err := filepath.Glob(filepath.Join("..", "..", "configs", "*.toml"))
	require.NoError(t, err)
	var checked int
	for _, path := range presets {
		if filepath.Base(path) == "dev.toml" {
			continue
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
