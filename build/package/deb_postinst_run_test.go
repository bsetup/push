package packaging

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// chown и chmod пишут по строке на файл независимо от группировки вызовов.
type maintainer struct {
	t    *testing.T
	dest string
	root string
	bin  string
	env  []string
	// noSbin скрывает системный policy-rc.d из /usr/sbin.
	noSbin bool
}

type maintainerRun struct {
	log string
	out string
	err error
}

func newMaintainer(t *testing.T) *maintainer {
	t.Helper()
	m := &maintainer{t: t, dest: stage(t, "bookworm", "amd64"), root: t.TempDir(), bin: t.TempDir()}
	system := map[string]string{}
	for _, name := range []string{"chmod", "od"} {
		p, err := exec.LookPath(name)
		require.NoErrorf(t, err, "настоящая команда %s", name)
		system[name] = p
	}
	shims := map[string]string{
		"getent":   logged("getent"),
		"groupadd": logged("groupadd"),
		"useradd":  logged("useradd"),
		"chown":    perFile("chown", ""),
		"chmod":    perFile("chmod", system["chmod"]),

		"od": logged("od") + "[ -z \"$SHIM_OD_OUT\" ] || { printf '%s\\n' \"$SHIM_OD_OUT\"; exit 0; }\n" +
			"exec " + system["od"] + " \"$@\"\n",

		"install": logged("install") + "dir=\nwhile [ $# -gt 0 ]; do\n  case $1 in\n" +
			"    -d) dir=1 ;;\n    -m|-o|-g) shift ;;\n    -*) ;;\n" +
			"    *) [ -z \"$dir\" ] || mkdir -p \"$1\" ;;\n  esac\n  shift\ndone\n",
		"systemctl": logged("systemctl") + "[ \"$*\" != \"--quiet is-active bsetup-pushd.service\" ] || " +
			"exit \"${SHIM_ACTIVE_EXIT:-0}\"\n",

		"deb-systemd-helper": logged("deb-systemd-helper") +
			"case $1 in\n  mask) mkdir -p \"${SHIM_MASKED%/*}\"; : >\"$SHIM_MASKED\" ;;\n" +
			"  unmask) rm -f \"$SHIM_MASKED\" ;;\nesac\n" +
			"[ \"$1 $2\" != \"--quiet was-enabled\" ] || exit \"${SHIM_WAS_ENABLED_EXIT:-0}\"\n",
		"deb-systemd-invoke": logged("deb-systemd-invoke") + "[ \"$1\" != start ] || exit \"${SHIM_START_EXIT:-0}\"\n" +
			"[ \"$1\" != try-restart ] || exit \"${SHIM_RESTART_EXIT:-0}\"\n",
	}
	maps.Copy(shims, upgradeShims())
	for name, body := range shims {
		require.NoError(t, os.WriteFile(filepath.Join(m.bin, name), []byte(body), 0o755))
	}
	return m
}

func logged(name string) string {
	return "#!/bin/sh\necho \"" + name + " $*\" >> \"$SHIM_LOG\"\n"
}

func perFile(name, then string) string {
	body := "#!/bin/sh\nhead=$1; shift\nfor f in \"$@\"; do\n" +
		"  [ -e \"$f\" ] || { echo \"" + name + ": cannot access '$f'\" >&2; exit 1; }\n" +
		"  echo \"" + name + " $head $f\" >> \"$SHIM_LOG\"\ndone\n"
	if then != "" {
		body += "exec " + then + " \"$head\" \"$@\"\n"
	}
	return body
}

func (m *maintainer) live() *maintainer {
	require.NoError(m.t, os.MkdirAll(m.path("/run/systemd/system"), 0o755))
	return m
}

func (m *maintainer) with(vars ...string) *maintainer {
	m.env = append(m.env, vars...)
	return m
}

func (m *maintainer) path(abs string) string { return filepath.Join(m.root, filepath.FromSlash(abs)) }

// На macOS временный каталог лежит под /var, поэтому замена должна быть однопроходной.
func (m *maintainer) rooted(text string) string {
	return strings.NewReplacer("/etc/", m.root+"/etc/", "/var/", m.root+"/var/", "/run/", m.root+"/run/").
		Replace(text)
}

func (m *maintainer) file(abs, body string) *maintainer {
	require.NoError(m.t, os.MkdirAll(filepath.Dir(m.path(abs)), 0o755))
	require.NoError(m.t, os.WriteFile(m.path(abs), []byte(body), 0o644))
	return m
}

func (m *maintainer) run(name string, args ...string) maintainerRun {
	m.t.Helper()
	script := m.rooted(string(readTree(m.t, m.dest, "/DEBIAN/"+name)))
	scriptPath := filepath.Join(m.t.TempDir(), name)
	require.NoError(m.t, os.WriteFile(scriptPath, []byte(script), 0o755))
	logPath := filepath.Join(m.t.TempDir(), "shims.log")

	path := filepath.SplitList(os.Getenv("PATH"))
	if m.noSbin {
		path = slices.DeleteFunc(path, func(dir string) bool { return filepath.Base(dir) == "sbin" })
	}
	cmd := exec.Command("sh", append([]string{scriptPath}, args...)...)
	cmd.Stdin = strings.NewReader(dpkgStdin)
	cmd.Env = append(os.Environ(), "PATH="+strings.Join(append([]string{m.bin}, path...), string(os.PathListSeparator)),
		"SHIM_LOG="+logPath, "SHIM_MASKED="+m.path(maskedState))
	cmd.Env = append(cmd.Env, m.env...)
	out, err := cmd.CombinedOutput()
	body, _ := os.ReadFile(logPath)
	return maintainerRun{log: string(body), out: string(out), err: err}
}

func (m *maintainer) firstInstall() maintainerRun { return m.run("postinst", "configure", "") }

func (m *maintainer) upgrade() maintainerRun { return m.run("postinst", "configure", "0.0.1") }

func (r maintainerRun) calls(name string) []string {
	var got []string
	for _, line := range strings.Split(r.log, "\n") {
		if strings.HasPrefix(line, name+" ") {
			got = append(got, line)
		}
	}
	return got
}

func TestPostinstOpensTheConfigToTheService(t *testing.T) {
	m := newMaintainer(t).file(installedConfig, readSource(t, conffileSource))

	r := m.upgrade()

	require.NoErrorf(t, r.err, "postinst configure обязан пройти:\n%s", r.out)
	assert.Containsf(t, r.log, "chown root:"+serviceUser+" "+m.path(installedConfig),
		"владелец основного файла — root и группа сервиса:\n%s", r.log)
	assert.Containsf(t, r.log, "chmod 0640 "+m.path(installedConfig), "права основного файла — 0640:\n%s", r.log)
}

func TestPostinstSurvivesAMissingConfiguration(t *testing.T) {
	m := newMaintainer(t)

	r := m.upgrade()

	require.NoErrorf(
		t,
		r.err,
		"postinst configure без основного файла обязан пройти, иначе пакет остаётся «iF»:\n%s",
		r.out,
	)
	assert.Emptyf(t, r.calls("chown"), "chown нечего: основного файла нет:\n%s", r.log)
	assert.Containsf(t, r.log, "install -d -o "+serviceUser, "каталоги данных заводятся и без конфигурации:\n%s", r.log)
}

func TestPostinstCreatesSetgidConfDirs(t *testing.T) {
	for name, run := range map[string]func(*maintainer) maintainerRun{
		"первая установка": (*maintainer).firstInstall,
		"апгрейд":          (*maintainer).upgrade,
	} {
		t.Run(name, func(t *testing.T) {
			m := newMaintainer(t)

			r := run(m)

			require.NoErrorf(t, r.err, "postinst configure обязан пройти:\n%s", r.out)
			line := installLine(t, r.log, "install -d", m.path(etcConfD))
			flags := map[string]string{}
			for i := 0; i+1 < len(line); i++ {
				if line[i] == "-m" || line[i] == "-o" || line[i] == "-g" {
					flags[line[i]] = line[i+1]
				}
			}
			assert.Equalf(t, map[string]string{"-m": "2750", "-o": "root", "-g": serviceUser}, flags,
				"conf.d и tenants.d — 2750 root:%s: %v", serviceUser, line)
			assert.Containsf(t, line, m.path(etcTenantsD), "tenants.d заводится тем же вызовом, с теми же правами: %v", line)
			assert.DirExistsf(t, m.path(etcTenantsD), "tenants.d на месте после настройки")
		})
	}
}
