package packaging

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// conffileSource — исходник /etc/bsetup-pushd/config.toml пакета и образа.
const conffileSource = "config/config.toml"

func keyEnv(name string) (string, bool) {
	if name == "BSPUSH_TENANT_DEFAULT_KEY" {
		return "ключ-теста-conffile", true
	}
	return "", false
}

// Conffile пакета — минимальный: в нём названо только то, чего умолчания
// знать не могут, — арендатор с ключом подписи (ADR-0067) и путь к базе. Всё
// остальное берётся из умолчаний режима, и правка умолчаний в новой версии
// доходит до установок, а не застывает в файле, который апгрейд не трогает.
func TestConffileNamesOnlyWhatDefaultsCannotKnow(t *testing.T) {
	body, err := os.ReadFile(conffileSource)
	require.NoErrorf(t, err, "conffile пакета обязан лежать в build/package/%s", conffileSource)

	var doc map[string]any
	md, err := toml.Decode(string(body), &doc)
	require.NoErrorf(t, err, "conffile обязан разбираться как TOML")

	var keys []string
	for _, k := range md.Keys() {
		if len(k) > 1 { // ключи, а не таблицы
			keys = append(keys, k.String())
		}
	}
	sort.Strings(keys)

	assert.Equalf(t, []string{"store.dsn", "tenant.id", "tenant.key"}, keys,
		"conffile обязан называть только арендатора с ключом подписи и путь к базе, остальное — умолчания режима")
}

// Минимальный conffile разрешается ровно в ту конфигурацию, что пресет
// standalone: пакет ставит тот же сервер, что и раньше, а пресет остаётся
// справочником в examples/.
func TestConffileResolvesToTheStandalonePreset(t *testing.T) {
	minimal, err := os.ReadFile(conffileSource)
	require.NoError(t, err)
	preset, err := os.ReadFile(filepath.Join("..", "..", "configs", "standalone.toml"))
	require.NoError(t, err)

	got, warnings, err := config.Parse(minimal, keyEnv)
	require.NoErrorf(t, err, "conffile с ключом обязан проходить валидацию, предупреждения: %v", warnings)
	want, _, err := config.Parse(preset, keyEnv)
	require.NoError(t, err)
	// `trusted_proxies = []` пресета и отсутствие ключа — одно и то же «нет
	// доверенных сетей»; различает их только представление пустого списка.
	for _, c := range []*config.Config{&got, &want} {
		if len(c.Security.TrustedProxies) == 0 {
			c.Security.TrustedProxies = nil
		}
	}

	assert.Equalf(t, want, got, "conffile пакета обязан давать ту же конфигурацию, что пресет standalone")
}

// Conffile не меняется между версиями: изменённый в пакете conffile,
// который администратор тоже правил, — вопрос dpkg на апгрейде, а без tty —
// отказ установки. Суммы ниже — файлы, поставленные в 1.0.0, а config.toml и
// default/bsetup-pushd — в редакции ADR-0067, logrotate — ADR-0070; правка любого из них —
// осознанное решение, и его последствие для апгрейда обязано быть описано в
// заметках к выпуску (docs/deployment.md §4.2).
func TestConffilesStayTheSameBetweenVersions(t *testing.T) {
	frozen := map[string]string{
		conffileSource:           "72b00bdb66b292c9b2dc6009a77142be1ef0f860584415ceb86b8fbe642887d2",
		"default/bsetup-pushd":   "8280af33d447f28164acf2c23b147c6883f15e2fa5140870029eb2eea9f8d802",
		"logrotate/bsetup-pushd": "5f1743890859cea6b3cb62da5f2a72761d12351fc2ac8cd7bee6eb5fdef84ad5",
	}

	for path, want := range frozen {
		body, err := os.ReadFile(path)
		require.NoErrorf(t, err, "conffile %s", path)
		sum := sha256.Sum256(body)

		assert.Equalf(t, want, hex.EncodeToString(sum[:]),
			"conffile %s изменился: у администратора, правившего его, апгрейд спросит, чей файл оставить", path)
	}
}

// Пакет ставит именно минимальный conffile и закрывает его от чтения всеми:
// в нём ключ подписи (NFR-22).
func TestPackageInstallsTheMinimalConffile(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	want, err := os.ReadFile(conffileSource)
	require.NoError(t, err)

	assert.Equalf(t, string(want), string(readTree(t, dest, installedConfig)),
		"/etc/bsetup-pushd/config.toml пакета — минимальный conffile, а не копия пресета")
	assert.Equalf(t, fs.FileMode(0o640), modeOf(t, dest, installedConfig),
		"conffile несёт ключ арендатора и не должен читаться всеми")
}
