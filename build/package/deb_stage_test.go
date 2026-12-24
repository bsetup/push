package packaging

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	buildScript = "deb/build.sh"

	testVersion = "1.2.3"

	testSourceDateEpoch = 1760000000
)

var elfMachine = map[string]byte{"amd64": 0x3e, "arm64": 0xb7}

var bookwormAMD64Fixture func() (string, error)

func TestMain(m *testing.M) {
	var work string
	bookwormAMD64Fixture = sync.OnceValues(func() (string, error) {
		var err error
		work, err = os.MkdirTemp("", "bspush-deb-stage-")
		if err != nil {
			return "", fmt.Errorf("создание каталога раскладки: %w", err)
		}
		dest, output, err := stageIn(work, "bookworm", "amd64", fakeELF("amd64"))
		if err != nil {
			return "", fmt.Errorf("%s stage: %w\n%s", buildScript, err, output)
		}
		return dest, nil
	})

	code := m.Run()
	if work != "" {
		if err := os.RemoveAll(work); err != nil {
			fmt.Fprintf(os.Stderr, "очистка раскладки: %v\n", err)
			code = 1
		}
	}
	os.Exit(code)
}

// fakeELF создаёт только заголовок: раскладке не нужен исполняемый бинарь.
func fakeELF(arch string) []byte {
	header := make([]byte, 64)
	copy(header, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	header[16] = 2 // ET_EXEC
	header[18] = elfMachine[arch]
	header[20] = 1 // EV_CURRENT
	return slices.Concat(header, []byte("метка теста раскладки\n"))
}

func stageWith(t *testing.T, dist, arch string, binary []byte, extraEnv ...string) (string, string, error) {
	t.Helper()

	return stageIn(t.TempDir(), dist, arch, binary, extraEnv...)
}

func stageIn(work, dist, arch string, binary []byte, extraEnv ...string) (string, string, error) {
	dest := filepath.Join(work, "tree")
	path := filepath.Join(work, "bsetup-pushd")
	if err := os.WriteFile(path, binary, 0o755); err != nil {
		return dest, "", fmt.Errorf("запись ELF: %w", err)
	}

	cmd := exec.Command("bash", buildScript, "stage",
		"--dest", dest,
		"--version", testVersion,
		"--dist", dist,
		"--arch", arch,
		"--binary", path,
	)
	cmd.Env = append(
		os.Environ(),
		append([]string{"SOURCE_DATE_EPOCH=" + strconv.Itoa(testSourceDateEpoch)}, extraEnv...)...)
	out, err := cmd.CombinedOutput()
	return dest, string(out), err
}

func stage(t *testing.T, dist, arch string) string {
	t.Helper()
	if dist == "bookworm" && arch == "amd64" {
		dest, err := bookwormAMD64Fixture()
		require.NoErrorf(t, err, "%s stage завершился ошибкой", buildScript)
		return dest
	}

	dest, out, err := stageWith(t, dist, arch, fakeELF(arch))
	require.NoErrorf(t, err, "%s stage завершился ошибкой:\n%s", buildScript, out)
	return dest
}

func inTree(t *testing.T, dest, path string) string {
	t.Helper()
	return filepath.Join(dest, filepath.FromSlash(strings.TrimPrefix(path, "/")))
}

func readTree(t *testing.T, dest, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(inTree(t, dest, path))
	require.NoErrorf(t, err, "пакет обязан содержать %s", path)
	return body
}

func modeOf(t *testing.T, dest, path string) fs.FileMode {
	t.Helper()
	info, err := os.Stat(inTree(t, dest, path))
	require.NoErrorf(t, err, "пакет обязан содержать %s", path)
	return info.Mode().Perm()
}

func treeFiles(t *testing.T, dest string) []string {
	t.Helper()

	var files []string
	require.NoError(t, filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, relErr := filepath.Rel(dest, path)
		if relErr != nil {
			return relErr
		}
		files = append(files, "/"+filepath.ToSlash(rel))
		return nil
	}))
	sort.Strings(files)
	return files
}

func presets(t *testing.T) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join("..", "..", "configs", "*.toml"))
	require.NoError(t, err)
	require.NotEmptyf(t, found, "в configs/ нет ни одного пресета")

	var shipped []string
	for _, f := range found {
		if filepath.Base(f) != devPreset {
			shipped = append(shipped, f)
		}
	}
	return shipped
}

func samples(t *testing.T) []string {
	t.Helper()
	var found []string
	for _, dir := range []string{"conf.d", "tenants.d"} {
		matches, err := filepath.Glob(filepath.Join("..", "..", "configs", dir, "*.toml"))
		require.NoError(t, err)
		require.NotEmptyf(t, matches, "в configs/%s нет ни одного образца", dir)
		for _, m := range matches {
			found = append(found, dir+"/"+filepath.Base(m))
		}
	}
	return found
}

const devPreset = "dev.toml"

func dep5(t *testing.T, doc string) []map[string]string {
	t.Helper()

	var paragraphs []map[string]string
	for _, block := range strings.Split(strings.TrimSpace(doc), "\n\n") {
		p := map[string]string{}
		last := ""
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(line, " ") {
				require.NotEmptyf(t, last, "продолжение %q вне поля", line)
				cont := strings.TrimPrefix(line, " ")
				if cont == "." {
					cont = ""
				}
				p[last] += "\n" + cont
				continue
			}
			key, value, ok := strings.Cut(line, ":")
			require.Truef(t, ok, "строка copyright %q не вида «Поле: значение»", line)
			last = key
			p[key] = strings.TrimSpace(value)
		}
		paragraphs = append(paragraphs, p)
	}
	require.NotEmptyf(t, paragraphs, "copyright пуст")
	return paragraphs
}

func controlFields(t *testing.T, dest string) map[string]string {
	t.Helper()

	fields := map[string]string{}
	last := ""
	body := strings.TrimRight(string(readTree(t, dest, "/DEBIAN/control")), "\n")
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			require.NotEmptyf(t, last, "продолжение %q не относится ни к одному полю", line)
			fields[last] += "\n" + strings.TrimSpace(line)
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		require.Truef(t, ok, "строка control %q не в формате «Поле: значение»", line)
		last = key
		fields[key] = strings.TrimSpace(value)
	}
	return fields
}
