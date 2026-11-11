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

// postinstShims — подменные команды postinst: пишут свои аргументы в журнал
// $SHIM_LOG; chown и chmod — строкой на файл («chown владелец путь»), чтобы
// проверка не зависела от того, сколько файлов в одном вызове, и отказывают,
// как настоящие, если файла нет.
var postinstShims = map[string]string{
	"getent":             "#!/bin/sh\necho \"getent $*\" >> \"$SHIM_LOG\"\n",
	"groupadd":           "#!/bin/sh\necho \"groupadd $*\" >> \"$SHIM_LOG\"\n",
	"useradd":            "#!/bin/sh\necho \"useradd $*\" >> \"$SHIM_LOG\"\n",
	"install":            "#!/bin/sh\necho \"install $*\" >> \"$SHIM_LOG\"\n",
	"systemctl":          "#!/bin/sh\necho \"systemctl $*\" >> \"$SHIM_LOG\"\n",
	"deb-systemd-invoke": "#!/bin/sh\necho \"deb-systemd-invoke $*\" >> \"$SHIM_LOG\"\n",
	"chown":              perFile("chown"),
	"chmod":              perFile("chmod"),
}

// perFile — подменная chown или chmod: первый аргумент — владелец или права,
// дальше — файлы.
func perFile(name string) string {
	return "#!/bin/sh\nhead=$1; shift\nfor f in \"$@\"; do\n" +
		"  [ -e \"$f\" ] || { echo \"" + name + ": cannot access '$f'\" >&2; exit 1; }\n" +
		"  echo \"" + name + " $head $f\" >> \"$SHIM_LOG\"\ndone\n"
}

// runPostinstConfigure исполняет postinst configure из дерева пакета на
// подменном корне: абсолютные /etc, /var и /run скрипта переписаны на каталог
// теста (живого systemd там нет), команды, меняющие систему, — подменные.
// present — файлы конфигурации, которые лежат на месте к запуску.
func runPostinstConfigure(t *testing.T, present ...string) (root, log, output string, err error) {
	t.Helper()
	dest := stage(t, "bookworm", "amd64")
	root = t.TempDir()
	// Один проход: каталог теста сам лежит под /var на macOS, и повторная
	// замена переписала бы уже переписанное.
	script := strings.NewReplacer("/etc/", root+"/etc/", "/var/", root+"/var/", "/run/", root+"/run/").
		Replace(string(readTree(t, dest, "/DEBIAN/postinst")))
	for _, path := range present {
		require.NoError(t, os.MkdirAll(filepath.Join(root, filepath.Dir(path)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte("# конфигурация\n"), 0o644))
	}

	bin := t.TempDir()
	for name, body := range postinstShims {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755))
	}
	scriptPath := filepath.Join(t.TempDir(), "postinst")
	require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o755))
	logPath := filepath.Join(t.TempDir(), "shims.log")

	cmd := exec.Command("sh", scriptPath, "configure", "0.0.1")
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "SHIM_LOG="+logPath)
	out, err := cmd.CombinedOutput()
	body, _ := os.ReadFile(logPath)
	return root, string(body), string(out), err
}

// Обе конфигурации на месте — обе отданы группе сервиса с правами 0640: дерево
// пакета распаковывается от root:root, и без этого процесс юнита не прочитал
// бы собственную конфигурацию.
func TestPostinstOpensBothConfigurationsToTheService(t *testing.T) {
	root, log, out, err := runPostinstConfigure(t, installedConfig, installedEnv)

	require.NoErrorf(t, err, "postinst configure обязан пройти:\n%s", out)
	for _, path := range []string{installedConfig, installedEnv} {
		assert.Containsf(
			t,
			log,
			"chown root:"+serviceUser+" "+root+path,
			"владелец %s — root и группа сервиса:\n%s",
			path,
			log,
		)
		assert.Containsf(t, log, "chmod 0640 "+root+path, "права %s — 0640:\n%s", path, log)
	}
}

// Финальная проверка, Ф-М7: /etc/default/bsetup-pushd юнит считает
// необязательным (EnvironmentFile=-), а удалённый администратором conffile
// dpkg при апгрейде не восстанавливает (без --force-confmiss). postinst падал
// на chown отсутствующего файла, пакет оставался «iF», apt отказывал на любой
// операции, а try-restart нового бинаря не выполнялся. Отсутствующую
// конфигурацию postinst пропускает, остальную открывает сервису как обычно.
func TestPostinstSurvivesAMissingConfiguration(t *testing.T) {
	for _, tc := range []struct{ missing, present string }{
		{installedEnv, installedConfig},
		{installedConfig, installedEnv},
	} {
		t.Run(tc.missing, func(t *testing.T) {
			root, log, out, err := runPostinstConfigure(t, tc.present)

			require.NoErrorf(t, err, "postinst configure без %s обязан пройти, иначе пакет остаётся «iF»:\n%s", tc.missing, out)
			assert.Containsf(
				t,
				log,
				"chown root:"+serviceUser+" "+root+tc.present,
				"оставшаяся конфигурация открыта сервису:\n%s",
				log,
			)
			assert.Containsf(t, log, "chmod 0640 "+root+tc.present, "права оставшейся конфигурации:\n%s", log)
			assert.Containsf(t, log, "install -d -o "+serviceUser, "каталоги данных заводятся и без конфигурации:\n%s", log)
		})
	}
}
