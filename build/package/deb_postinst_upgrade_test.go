package packaging

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// restartPending — метка перезапуска: postinst ставит её перед try-restart,
// снимает удачная настройка; по ней повтор настройки запускает сервис start.
const restartPending = stateDir + "/.postinst-restart-pending"

// checkStdout — что подменная проверка печатает на stdout, как config: файлы и
// порталы.
const checkStdout = "конфигурация корректна\nфайлы:\n  /etc/bsetup-pushd/config.toml\n" +
	"арендатор default: /etc/bsetup-pushd/tenants.d/default.toml"

// policyNoise — с чего начинается вывод подменного policy-rc.d в stdout и
// stderr: postinst его глушит.
const policyNoise = "policy-rc.d шумит"

// dpkgStdin — stdin maintainer-скрипта: терминал, который dpkg отдаёт
// скриптам, проверке конфигурации не достаётся.
const dpkgStdin = "ввод терминала dpkg\n"

// upgradeShims — подменные команды апгрейда.
func upgradeShims() map[string]string {
	return map[string]string{
		// Проверка конфигурации новым бинарём: прочитанный stdin — в журнал
		// строками «check-stdin», на stdout — то, что печатает config, в
		// stderr — SHIM_CHECK_STDERR, код — SHIM_CHECK_EXIT.
		"systemd-run": logged("systemd-run") +
			"while IFS= read -r line; do echo \"check-stdin $line\" >> \"$SHIM_LOG\"; done\n" +
			"printf '%s\\n' '" + checkStdout + "'\n" +
			"[ -z \"$SHIM_CHECK_STDERR\" ] || printf '%s\\n' \"$SHIM_CHECK_STDERR\" >&2\n" +
			"exit \"${SHIM_CHECK_EXIT:-0}\"\n",
		// policy-rc.d подменный всегда: в контейнере на базе образа Debian
		// настоящий /usr/sbin/policy-rc.d отвечает 101, и PATH его нашёл бы.
		// Код — SHIM_POLICY_EXIT, по умолчанию 0: действие разрешено.
		"policy-rc.d": logged("policy-rc.d") + "echo '" + policyNoise + " в stdout'\n" +
			"echo '" + policyNoise + " в stderr' >&2\nexit \"${SHIM_POLICY_EXIT:-0}\"\n",
	}
}

// withoutPolicyRcD — policy-rc.d нет: ни подменного, ни настоящего из
// каталогов sbin.
func (m *maintainer) withoutPolicyRcD() *maintainer {
	require.NoError(m.t, os.Remove(filepath.Join(m.bin, "policy-rc.d")))
	m.noSbin = true
	return m
}

// configCheck — строка журнала проверки конфигурации перед перезапуском:
// ExecStartPre юнита под его User= и с его EnvironmentFile=, в сроке и без
// следа в failed, на подменном корне.
func (m *maintainer) configCheck(t *testing.T) string {
	t.Helper()
	u := readUnit(t)
	return m.rooted("systemd-run --pipe --wait --quiet --collect -p RuntimeMaxSec=90 -p User=" +
		u.one(t, "Service", "User") + " -p EnvironmentFile=" + u.one(t, "Service", "EnvironmentFile") + " " +
		u.one(t, "Service", "ExecStartPre"))
}

// Апгрейд работающего сервиса сначала проверяет конфигурацию новым бинарём и
// только затем перезапускает (ADR-0074). Проверка — та же команда, что
// ExecStartPre юнита, под его пользователем и с его файлом окружения: голый
// config от root не видел бы переменных BSPUSH_* из /etc/default и читал бы
// порталы, закрытые от сервиса. --collect не оставляет отвергнувшую проверку
// юнитом в failed, RuntimeMaxSec ограничивает её срок. stdin dpkg ей не
// достаётся, а её stdout не попадает в основной файл.
func TestPostinstChecksConfigBeforeRestartingActiveService(t *testing.T) {
	conffile := readSource(t, conffileSource)
	m := newMaintainer(t).live().file(installedConfig, conffile)

	r := m.upgrade()

	require.NoErrorf(t, r.err, "апгрейд с принятой конфигурацией обязан пройти:\n%s", r.out)
	calls := r.systemdCalls()
	active := slices.Index(calls, "systemctl --quiet is-active "+unitName)
	check := slices.Index(calls, m.configCheck(t))
	restart := slices.Index(calls, "deb-systemd-invoke try-restart "+unitName)
	require.GreaterOrEqualf(t, check, 0,
		"апгрейд работающего сервиса проверяет конфигурацию командой ExecStartPre с пользователем и окружением юнита: %v",
		calls)
	assert.Lessf(t, active, check, "проверяется сервис, о котором известно, что он работает: %v", calls)
	assert.Lessf(t, check, restart, "проверка — до перезапуска, а не после: %v", calls)
	assert.NoDirExistsf(t, m.path(restartPending), "перезапуск прошёл — метки перезапуска нет")
	assert.Emptyf(t, r.calls("check-stdin"), "stdin dpkg проверке не достаётся:\n%s", r.log)
	body, err := os.ReadFile(m.path(installedConfig))
	require.NoError(t, err)
	assert.Equalf(t, conffile, string(body), "вывод проверки не попадает в основной файл")
}

// Конфигурация, которую новый бинарь отвергает, проваливает настройку без
// перезапуска: прежний процесс продолжает обслуживать порталы. Причина (вывод
// проверки) стоит выше сообщения, которое велит исправить конфигурацию и
// повторить dpkg --configure -a; повтор проверяет снова и перезапускает.
func TestPostinstKeepsOldProcessWhenNewBinaryRejectsConfig(t *testing.T) {
	const reason = `арендатор "default" (/etc/bsetup-pushd/tenants.d/default.toml): key: ключ подписи пуст`
	m := newMaintainer(t).live().with("SHIM_CHECK_EXIT=1", "SHIM_CHECK_STDERR="+reason).
		file(installedConfig, readSource(t, conffileSource))

	r := m.upgrade()

	require.Errorf(t, r.err, "отвергнутая новым бинарём конфигурация обязана провалить настройку:\n%s", r.out)
	assert.Emptyf(t, r.calls("deb-systemd-invoke"),
		"сервис не перезапускается и не останавливается — работает прежний процесс:\n%s", r.log)
	for _, want := range []string{reason, "не принимает конфигурацию", "работает прежний процесс", "dpkg --configure -a",
		"90 секунд"} {
		assert.Containsf(t, r.out, want, "сообщение об отказе называет %q:\n%s", want, r.out)
	}
	assert.Lessf(t, strings.Index(r.out, reason), strings.Index(r.out, "не принимает конфигурацию"),
		"причина отказа — выше сообщения, которое на неё ссылается:\n%s", r.out)
	assert.NoDirExistsf(t, m.path(restartPending), "перезапуска не было — метки перезапуска нет, повтор снова проверит")

	r = m.with("SHIM_CHECK_EXIT=0", "SHIM_CHECK_STDERR=").upgrade()

	require.NoErrorf(t, r.err, "после исправления повтор настройки обязан пройти:\n%s", r.out)
	calls := r.systemdCalls()
	check := slices.Index(calls, m.configCheck(t))
	require.GreaterOrEqualf(t, check, 0, "повтор проверяет конфигурацию снова: %v", calls)
	assert.Lessf(t, check, slices.Index(calls, "deb-systemd-invoke try-restart "+unitName),
		"и затем перезапускает сервис: %v", calls)
}

// Остановленный сервис апгрейд не перезапускает (try-restart), и проверять
// перед перезапуском нечего: конфигурацию проверит ExecStartPre, когда
// администратор запустит сервис. Подменная проверка здесь отказывает, поэтому
// настройка проходит, только если postinst её не вызывает.
func TestPostinstSkipsCheckWhenServiceInactive(t *testing.T) {
	m := newMaintainer(t).live().with("SHIM_ACTIVE_EXIT=3", "SHIM_CHECK_EXIT=1").
		file(installedConfig, readSource(t, conffileSource))

	r := m.upgrade()

	require.NoErrorf(t, r.err, "апгрейд остановленного сервиса обязан пройти:\n%s", r.out)
	assert.Emptyf(t, r.calls("systemd-run"), "остановленный сервис не проверяется:\n%s", r.log)
	assert.Containsf(t, r.systemdCalls(), "deb-systemd-invoke try-restart "+unitName,
		"try-restart остаётся — остановленный сервис он не поднимает: %v", r.systemdCalls())
	assert.NoDirExistsf(t, m.path(restartPending), "метка перезапуска снята")
	assert.Emptyf(t, strings.TrimSpace(r.out), "перезапускать нечего — апгрейд молчит:\n%s", r.out)
}

// Установка с нуля (первая, повторная после удаления по маске и повтор после
// отказа старта по метке) запускает сервис start без проверки конфигурации:
// её делает ExecStartPre, а отказ старта сам проваливает установку (ADR-0073).
// Удачная настройка снимает и оставшуюся метку перезапуска: сервис работает на
// этой версии, и следующий апгрейд снова проверяет конфигурацию и делает
// try-restart.
func TestPostinstSkipsCheckOnFreshInstall(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(*maintainer)
		run     func(*maintainer) maintainerRun
	}{
		"первая установка": {func(*maintainer) {}, (*maintainer).firstInstall},
		"повторная после удаления": {
			func(m *maintainer) { m.file(maskedState, "") },
			(*maintainer).upgrade,
		},
		"повтор после отказа старта": {
			func(m *maintainer) { require.NoError(m.t, os.MkdirAll(m.path(startPending), 0o755)) },
			(*maintainer).upgrade,
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMaintainer(t).live().with("SHIM_CHECK_EXIT=1").file(installedConfig, readSource(t, conffileSource))
			c.prepare(m)
			require.NoError(t, os.MkdirAll(m.path(restartPending), 0o755))

			r := c.run(m)

			require.NoErrorf(t, r.err, "установка с нуля обязана пройти:\n%s", r.out)
			assert.Emptyf(t, r.calls("systemd-run"), "установка с нуля конфигурацию перед стартом не проверяет:\n%s", r.log)
			assert.Containsf(t, r.systemdCalls(), "deb-systemd-invoke start "+unitName, "сервис запускается start")
			assert.NotContainsf(t, r.systemdCalls(), "deb-systemd-invoke try-restart "+unitName, "а не try-restart")
			assert.NoDirExistsf(t, m.path(restartPending), "удачная настройка снимает и метку перезапуска")
		})
	}
}

// Код 101 у policy-rc.d запрещает действия со службами: deb-systemd-invoke
// try-restart отвечает 0 и ничего не делает. Апгрейд проходит, как требует
// запрет, но сообщает, что прежний процесс работает и новая версия начнёт
// работу после перезапуска вручную. Конфигурацию проверка смотрит и при
// запрете: иначе перезапуск вручную уронил бы сервис. Запрещает только 101;
// 104–106 и отсутствие policy-rc.d запретом не считаются. У остановленного
// сервиса перезапускать нечего, и policy-rc.d не спрашивают. Вывод самого
// policy-rc.d в вывод апгрейда не попадает.
func TestPostinstUpgradeRespectsPolicyRcD(t *testing.T) {
	const message = "policy-rc.d запретил перезапуск"
	for name, c := range map[string]struct {
		setup   func(*maintainer) *maintainer
		denied  bool // апгрейд говорит о запрете
		queried bool // policy-rc.d спрошен о try-restart
	}{
		"101 у работающего сервиса": {func(m *maintainer) *maintainer { return m.with("SHIM_POLICY_EXIT=101") }, true, true},
		"101 у остановленного сервиса": {
			func(m *maintainer) *maintainer { return m.with("SHIM_POLICY_EXIT=101", "SHIM_ACTIVE_EXIT=3") },
			false, false,
		},
		"0":               {func(m *maintainer) *maintainer { return m }, false, true},
		"104":             {func(m *maintainer) *maintainer { return m.with("SHIM_POLICY_EXIT=104") }, false, true},
		"105":             {func(m *maintainer) *maintainer { return m.with("SHIM_POLICY_EXIT=105") }, false, true},
		"106":             {func(m *maintainer) *maintainer { return m.with("SHIM_POLICY_EXIT=106") }, false, true},
		"policy-rc.d нет": {(*maintainer).withoutPolicyRcD, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			m := c.setup(newMaintainer(t).live().file(installedConfig, readSource(t, conffileSource)))

			r := m.upgrade()

			require.NoErrorf(t, r.err, "апгрейд обязан пройти — запрет policy-rc.d не отказ:\n%s", r.out)
			assert.Containsf(t, r.systemdCalls(), "deb-systemd-invoke try-restart "+unitName,
				"перезапуск идёт через deb-systemd-invoke — он и слушается policy-rc.d: %v", r.systemdCalls())
			assert.NotContainsf(t, r.out, policyNoise, "вывод policy-rc.d заглушён:\n%s", r.out)
			assert.NoDirExistsf(t, m.path(restartPending), "метка снята: повтор настройки не обязан запускать сервис")
			if c.queried {
				assert.Equalf(t, []string{"policy-rc.d " + unitName + " try-restart"}, r.calls("policy-rc.d"),
					"postinst спрашивает policy-rc.d о том же действии, что deb-systemd-invoke:\n%s", r.log)
			} else {
				assert.Emptyf(t, r.calls("policy-rc.d"), "policy-rc.d не спрашивают:\n%s", r.log)
			}
			if !c.denied {
				assert.Emptyf(t, strings.TrimSpace(r.out), "запрета нет — апгрейд молчит:\n%s", r.out)
				return
			}
			assert.Containsf(t, r.systemdCalls(), m.configCheck(t), "конфигурация проверяется и при запрете перезапуска")
			for _, want := range []string{message, "работает прежний процесс", "systemctl restart bsetup-pushd"} {
				assert.Containsf(t, r.out, want, "апгрейд говорит о запрете и перезапуске вручную — %q:\n%s", want, r.out)
			}
		})
	}
}

// Проверка печатает на stdout файлы и порталы: в выводе апгрейда это шум,
// который прятал бы настоящее, поэтому он подавлен. Предупреждения и отказ
// config пишет в stderr, и они видны.
func TestPostinstCheckSuppressesConfigStdout(t *testing.T) {
	const warning = "переменная BSPUSH_TENANT_TYPO_KEY не относится ни к одному арендатору"
	m := newMaintainer(t).live().with("SHIM_CHECK_STDERR="+warning).file(installedConfig, readSource(t, conffileSource))

	r := m.upgrade()

	require.NoErrorf(t, r.err, "апгрейд обязан пройти:\n%s", r.out)
	require.NotEmptyf(t, r.calls("systemd-run"), "проверка была:\n%s", r.log)
	for _, line := range strings.Split(checkStdout, "\n") {
		assert.NotContainsf(t, r.out, strings.TrimSpace(line), "вывод config в выводе апгрейда не нужен:\n%s", r.out)
	}
	assert.Equalf(t, warning, strings.TrimSpace(r.out), "предупреждение проверки видно, остального вывода нет:\n%s", r.out)
}
