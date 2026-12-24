package packaging

import (
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Отказ перезапуска проваливает настройку: сервис после него не работает.
// Сообщение называет журнал и состояние юнита, повтор и копию базы SQLite для
// отката. Метка перезапуска остаётся: dpkg --configure -a передаёт ту же
// предыдущую версию, а try-restart остановленный сервис не поднял бы, поэтому
// повтор по метке запускает его start без проверки конфигурации (её делает
// ExecStartPre).
func TestPostinstFailsVisiblyWhenRestartFails(t *testing.T) {
	m := newMaintainer(t).live().with("SHIM_RESTART_EXIT=1").file(installedConfig, readSource(t, conffileSource))

	r := m.upgrade()

	require.Errorf(t, r.err, "отказ перезапуска обязан провалить настройку:\n%s", r.out)
	for _, want := range []string{"не запустилась", "сервис не работает", "journalctl -u bsetup-pushd",
		"systemctl status bsetup-pushd", "dpkg --configure -a", ".bak", "site/content/docs/deployment/upgrade.md"} {
		assert.Containsf(t, r.out, want, "сообщение об отказе перезапуска называет %q:\n%s", want, r.out)
	}
	assert.DirExistsf(t, m.path(restartPending), "метка перезапуска остаётся: повтор обязан запустить сервис")

	r = m.with("SHIM_ACTIVE_EXIT=3", "SHIM_RESTART_EXIT=0", "SHIM_START_EXIT=1").upgrade()

	require.Errorf(t, r.err, "повтор, на котором сервис снова не стартует, — снова отказ:\n%s", r.out)
	assert.Containsf(t, r.out, "не запустилась", "и снова с тем же сообщением:\n%s", r.out)
	assert.DirExistsf(t, m.path(restartPending), "метка остаётся до удачного старта")

	r = m.with("SHIM_START_EXIT=0", "SHIM_ACTIVE_EXIT=0").upgrade()

	require.NoErrorf(t, r.err, "повтор после исправления обязан пройти:\n%s", r.out)
	calls := r.systemdCalls()
	assert.Containsf(t, calls, "deb-systemd-invoke start "+unitName, "повтор запускает остановленный сервис: %v", calls)
	assert.NotContainsf(t, calls, "deb-systemd-invoke try-restart "+unitName,
		"try-restart не поднял бы остановленный сервис: %v", calls)
	assert.NoDirExistsf(t, m.path(restartPending), "сервис запущен — метка снята")

	r = m.upgrade()

	require.NoErrorf(t, r.err, "следующий апгрейд обязан пройти:\n%s", r.out)
	assert.Containsf(t, r.systemdCalls(), m.configCheck(t), "без метки апгрейд снова проверяет и перезапускает: %v",
		r.systemdCalls())
}

// Повтор после отказа старта или перезапуска снимает с юнита состояние failed
// прямо перед start (через deb-systemd-invoke, он спрашивает policy-rc.d):
// systemd 257 (Debian 13) иначе отвергает start в первую минуту после отказа
// как слишком частый, и dpkg --configure -a после исправления падал бы снова.
// Первому старту снимать нечего.
func TestPostinstRetryResetsFailedStateBeforeStart(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(*maintainer)
		run     func(*maintainer) maintainerRun
		retry   bool
	}{
		"повтор после отказа перезапуска": {
			func(m *maintainer) { require.NoError(m.t, os.MkdirAll(m.path(restartPending), 0o755)) },
			(*maintainer).upgrade, true,
		},
		"повтор после отказа старта": {
			func(m *maintainer) { require.NoError(m.t, os.MkdirAll(m.path(startPending), 0o755)) },
			(*maintainer).upgrade, true,
		},
		"первая установка":         {func(*maintainer) {}, (*maintainer).firstInstall, false},
		"повторная после удаления": {func(m *maintainer) { m.file(maskedState, "") }, (*maintainer).upgrade, false},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMaintainer(t).live().file(installedConfig, readSource(t, conffileSource))
			c.prepare(m)

			r := c.run(m)

			require.NoErrorf(t, r.err, "настройка обязана пройти:\n%s", r.out)
			calls := r.calls("deb-systemd-invoke")
			start := slices.Index(calls, "deb-systemd-invoke start "+unitName)
			require.GreaterOrEqualf(t, start, 0, "сервис запускается start: %v", calls)
			if !c.retry {
				assert.NotContainsf(t, calls, "deb-systemd-invoke reset-failed "+unitName,
					"первому старту снимать нечего: %v", calls)
				return
			}
			require.Positivef(t, start, "перед start — reset-failed: %v", calls)
			assert.Equalf(t, "deb-systemd-invoke reset-failed "+unitName, calls[start-1],
				"повтор снимает failed прямо перед start: %v", calls)
		})
	}
}

// deb-systemd-invoke start не запускает отключённый юнит и отвечает 0, как и
// на запрет policy-rc.d. Без особой обработки повтор после отказа перезапуска
// у сервиса, который администратор отключил, завершался бы успехом, а сервис
// лежал бы молча. Настройка не проваливается: отключение уважается. Она
// выводит причину, по которой сервис не работает, и команду запуска; метка
// снята.
func TestPostinstRetryOnDisabledUnitDoesNotFail(t *testing.T) {
	for name, c := range map[string]struct {
		policy string
		want   string
		not    string
	}{
		"юнит отключён":              {"0", "юнит отключён", "policy-rc.d"},
		"policy-rc.d запретил старт": {"101", "policy-rc.d запретил старт", "отключён"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMaintainer(t).live().with("SHIM_ACTIVE_EXIT=3", "SHIM_POLICY_EXIT="+c.policy).
				file(installedConfig, readSource(t, conffileSource))
			require.NoError(t, os.MkdirAll(m.path(restartPending), 0o755))

			r := m.upgrade()

			require.NoErrorf(t, r.err, "отключённый юнит или запрет — не отказ настройки:\n%s", r.out)
			assert.Containsf(t, r.systemdCalls(), "deb-systemd-invoke start "+unitName, "повтор пробует start")
			for _, want := range []string{c.want, "не запущен", "systemctl start bsetup-pushd"} {
				assert.Containsf(t, r.out, want, "вывод говорит, почему сервис не работает, — %q:\n%s", want, r.out)
			}
			assert.NotContainsf(t, r.out, c.not, "и не называет чужой причины:\n%s", r.out)
			assert.NoDirExistsf(t, m.path(restartPending), "метка снята: настройка завершена")
		})
	}
}

// Метки снимает любая удачная настройка, а не только ветка запуска: без
// живого systemd (chroot восстановления) запуска нет, и оставшаяся метка
// перезапуска заставила бы следующий настоящий апгрейд пропустить проверку и
// try-restart — start работающего сервиса ничего не делает.
func TestPostinstClearsMarksOnEverySuccessfulConfigure(t *testing.T) {
	for _, mark := range []string{restartPending, startPending} {
		t.Run(mark, func(t *testing.T) {
			m := newMaintainer(t).file(installedConfig, readSource(t, conffileSource))
			require.NoError(t, os.MkdirAll(m.path(mark), 0o755))

			r := m.upgrade()

			require.NoErrorf(t, r.err, "настройка без systemd обязана пройти:\n%s", r.out)
			assert.NoDirExistsf(t, m.path(mark), "удачная настройка снимает метку")

			r = m.live().upgrade()

			require.NoErrorf(t, r.err, "апгрейд обязан пройти:\n%s", r.out)
			assert.Containsf(t, r.systemdCalls(), m.configCheck(t), "следующий апгрейд проверяет конфигурацию: %v",
				r.systemdCalls())
			assert.NotContainsf(t, r.systemdCalls(), "deb-systemd-invoke start "+unitName,
				"и перезапускает try-restart, а не start: %v", r.systemdCalls())
		})
	}
}

// Каталог данных принадлежит сервису, и ссылку вместо метки может подложить он
// сам. Ссылка, даже висячая, считается меткой: настройка снимает саму ссылку и
// ничего не создаёт по её цели.
func TestPostinstPendingMarksDoNotFollowSymlinks(t *testing.T) {
	for name, c := range map[string]struct {
		mark string
		run  func(*maintainer) maintainerRun
	}{
		"метка перезапуска": {restartPending, (*maintainer).upgrade},
		"метка старта":      {startPending, (*maintainer).firstInstall},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMaintainer(t).live().file(installedConfig, readSource(t, conffileSource))
			target := m.path("/var/lib/elsewhere/planted")
			require.NoError(t, os.MkdirAll(m.path(stateDir), 0o755))
			require.NoError(t, os.Symlink(target, m.path(c.mark)))

			r := c.run(m)

			require.NoErrorf(t, r.err, "настройка обязана пройти:\n%s", r.out)
			assert.Containsf(t, r.calls("deb-systemd-invoke"), "deb-systemd-invoke reset-failed "+unitName,
				"висячая ссылка — метка: настройка — повтор: %v", r.calls("deb-systemd-invoke"))
			assert.NoDirExistsf(t, target, "по ссылке ничего не создано")
			_, err := os.Lstat(m.path(c.mark))
			assert.Truef(t, os.IsNotExist(err), "ссылка-метка снята удачной настройкой: %v", err)
		})
	}
}
