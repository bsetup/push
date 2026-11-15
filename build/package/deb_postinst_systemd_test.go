package packaging

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const unitName = "bsetup-pushd.service"

// maskedState — файл, который deb-systemd-helper mask оставляет на postrm
// remove: по нему postinst узнаёт повторную установку.
const maskedState = "/var/lib/systemd/deb-systemd-helper-masked/" + unitName

// startPending — метка незавершённого старта: postinst ставит её до попытки
// запуска и снимает после успеха; по ней повтор настройки запускает сервис.
const startPending = stateDir + "/.postinst-start-pending"

// systemdCalls — вызовы systemctl, deb-systemd-helper, deb-systemd-invoke и
// systemd-run по порядку.
func (r maintainerRun) systemdCalls() []string {
	var got []string
	for _, line := range strings.Split(r.log, "\n") {
		for _, name := range []string{"systemctl ", "deb-systemd-helper ", "deb-systemd-invoke ", "systemd-run "} {
			if strings.HasPrefix(line, name) {
				got = append(got, line)
			}
		}
	}
	return got
}

// Первая установка включает и запускает сервис по правилам
// dh_installsystemd (ADR-0073): маска снимается, was-enabled без файла
// состояния отвечает «включён», и юнит включается; запуск — start через
// deb-systemd-invoke, который уважает policy-rc.d. Без живого systemd (образ,
// chroot) ссылки и состояние всё равно заводятся — сервис поднимется на первой
// загрузке, — а systemctl и deb-systemd-invoke не зовутся вовсе.
func TestPostinstEnablesAndStartsOnFirstInstall(t *testing.T) {
	enable := []string{
		"deb-systemd-helper unmask " + unitName,
		"deb-systemd-helper --quiet was-enabled " + unitName,
		"deb-systemd-helper enable " + unitName,
	}
	t.Run("systemd работает", func(t *testing.T) {
		m := newMaintainer(t).live().file(installedConfig, readSource(t, conffileSource))

		r := m.firstInstall()

		require.NoErrorf(t, r.err, "первая установка обязана пройти:\n%s", r.out)
		assert.Equalf(t, slices.Concat([]string{"systemctl daemon-reload"}, enable, []string{
			"deb-systemd-invoke start " + unitName,
			"systemctl --quiet is-active " + unitName,
		}), r.systemdCalls(), "daemon-reload, включение, старт и проверка, что сервис работает")
		assert.Containsf(t, r.out, "установлен и запущен", "postinst говорит, что сервис работает:\n%s", r.out)
		assert.NoDirExistsf(t, m.path(startPending), "сервис стартовал — метки незавершённого старта нет")
	})
	t.Run("systemd не работает", func(t *testing.T) {
		m := newMaintainer(t).file(installedConfig, readSource(t, conffileSource))

		r := m.firstInstall()

		require.NoErrorf(t, r.err, "первая установка без systemd обязана пройти — так собирают образы:\n%s", r.out)
		assert.Equalf(t, enable, r.systemdCalls(), "без systemd — только ссылки и состояние deb-systemd-helper")
		assert.Containsf(t, r.out, "не запущен: systemd не работает", "postinst говорит, почему сервис не запущен:\n%s",
			r.out)
		assert.Containsf(t, r.out, "systemctl start bsetup-pushd", "и как его запустить:\n%s", r.out)
	})
	t.Run("policy-rc.d запретил старт", func(t *testing.T) {
		m := newMaintainer(t).live().with("SHIM_ACTIVE_EXIT=3", "SHIM_POLICY_EXIT=101").
			file(installedConfig, readSource(t, conffileSource))

		r := m.firstInstall()

		require.NoErrorf(t, r.err, "запрет policy-rc.d — не отказ установки:\n%s", r.out)
		for _, want := range []string{"не запущен: policy-rc.d запретил старт", "systemctl start bsetup-pushd"} {
			assert.Containsf(t, r.out, want, "сервис не работает — postinst говорит почему и как его запустить:\n%s",
				r.out)
		}
		// deb-systemd-invoke отвечает на запрет 0: запуск вручную вывод уже
		// назвал, и повтор настройки поднимать сервис не должен.
		assert.NoDirExistsf(t, m.path(startPending), "запрет policy-rc.d метку незавершённого старта снимает")
	})
}

// Апгрейд включает сервис, только если тот был включён: отключённый
// администратором остаётся отключённым (was-enabled → update-state), а
// перезапуск — try-restart: остановленный сервис апгрейд не поднимает.
// Включённый — включается заново: так deb-systemd-helper заводит ссылки
// изменившегося [Install]. Работающий сервис перед перезапуском проверяет
// конфигурацию новым бинарём (ADR-0074, deb_postinst_upgrade_test.go).
func TestPostinstRespectsAdminDisableOnUpgrade(t *testing.T) {
	for name, c := range map[string]struct {
		wasEnabledExit string
		want           string
	}{
		"отключён администратором": {"1", "deb-systemd-helper update-state " + unitName},
		"включён": {"0", "deb-systemd-helper enable " + unitName},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMaintainer(t).live().with("SHIM_WAS_ENABLED_EXIT="+c.wasEnabledExit).
				file(installedConfig, readSource(t, conffileSource))

			r := m.upgrade()

			require.NoErrorf(t, r.err, "апгрейд обязан пройти:\n%s", r.out)
			assert.Equalf(t, []string{
				"systemctl daemon-reload",
				"deb-systemd-helper unmask " + unitName,
				"deb-systemd-helper --quiet was-enabled " + unitName,
				c.want,
				"systemctl --quiet is-active " + unitName,
				m.configCheck(t),
				"deb-systemd-invoke try-restart " + unitName,
			}, r.systemdCalls(), "апгрейд не включает отключённое и не поднимает остановленное")
		})
	}
}

// Отказ старта при первой установке — отказ postinst (ADR-0073): пакет,
// «установленный» с неработающим сервисом, молча оставлял бы портал без
// push-сервера. Сообщение называет журнал, частую причину — порты оригинала
// — и как завершить установку, а ещё файл созданного ключа: повторная
// настройка его уже не создаёт и о нём не скажет.
func TestPostinstFailsVisiblyWhenFirstStartFails(t *testing.T) {
	m := newMaintainer(t).live().with("SHIM_START_EXIT=1").file(installedConfig, readSource(t, conffileSource))

	r := m.firstInstall()

	require.Errorf(t, r.err, "отказ старта обязан провалить postinst:\n%s", r.out)
	for _, want := range []string{"не запустился", "journalctl -u bsetup-pushd", "8010", "9010", "push-server",
		"dpkg --configure -a", defaultTenantPath, "pull.signature_key"} {
		assert.Containsf(t, r.out, want, "сообщение об отказе называет %q:\n%s", want, r.out)
	}
	assert.NotContainsf(t, r.out, "установлен и запущен", "об успехе после отказа не сообщается:\n%s", r.out)
	assert.FileExistsf(t, m.path(defaultTenantPath), "портал создан до старта — повторная настройка его не пересоздаёт")
	assert.NotContainsf(t, r.out, generatedKey(t, m), "вывод называет файл ключа, но не сам ключ:\n%s", r.out)
	assert.DirExistsf(t, m.path(startPending), "метка незавершённого старта остаётся до успешного повтора")
	assert.NoFileExistsf(t, m.path(maskedState), "юнит не маскирован — systemctl start администратора работает")
}

// Повторная установка после dpkg -r — установка с нуля, хотя dpkg передаёт
// ей версию прежней настройки, как апгрейду: снятие пакета остановило
// сервис, и try-restart апгрейда его не поднял бы — юнит включён, а не
// работает, и установка молчит. По маске, которую оставил postrm remove,
// postinst запускает сервис, как при первой установке, — с теми же
// сообщениями и тем же отказом. Портал, переживший удаление, остаётся как
// есть; создаётся он, только если порталов не осталось.
func TestPostinstStartsTheServiceOnReinstallAfterRemove(t *testing.T) {
	const own = "[[tenant]]\nid = \"default\"\nkey = \"ключ-портала-который-вписал-администратор\"\n"
	reinstall := func(m *maintainer) maintainerRun { return m.upgrade() }
	t.Run("портал на месте", func(t *testing.T) {
		m := newMaintainer(t).live().file(installedConfig, readSource(t, conffileSource)).
			file(defaultTenantPath, own).file(maskedState, "")

		r := reinstall(m)

		require.NoErrorf(t, r.err, "повторная установка обязана пройти:\n%s", r.out)
		assert.Equalf(t, []string{
			"systemctl daemon-reload",
			"deb-systemd-helper unmask " + unitName,
			"deb-systemd-helper --quiet was-enabled " + unitName,
			"deb-systemd-helper enable " + unitName,
			"deb-systemd-invoke start " + unitName,
			"systemctl --quiet is-active " + unitName,
		}, r.systemdCalls(), "повторная установка запускает сервис start, а не try-restart")
		assert.NoFileExistsf(t, m.path(maskedState), "маска снята")
		assert.NoDirExistsf(t, m.path(startPending), "сервис стартовал — метки незавершённого старта нет")
		assert.Containsf(t, r.out, "установлен и запущен", "повторная установка говорит, что сервис работает:\n%s", r.out)
		assert.NotContainsf(t, r.out, "случайный", "ключ портала не создавался — о случайном ключе ни слова:\n%s", r.out)
		assert.Emptyf(t, r.calls("od"), "портал на месте — ключ не генерируется:\n%s", r.log)
		body, err := os.ReadFile(m.path(defaultTenantPath))
		require.NoError(t, err)
		assert.Equalf(t, own, string(body), "портал администратора не тронут")
	})
	// Отключённый администратором юнит повторная установка не включает
	// (was-enabled → update-state), и deb-systemd-invoke start его не
	// запускает, отвечая 0. Вывод называет эту причину, а не systemd или
	// policy-rc.d.
	t.Run("юнит отключён администратором", func(t *testing.T) {
		m := newMaintainer(t).live().with("SHIM_WAS_ENABLED_EXIT=1", "SHIM_ACTIVE_EXIT=3").
			file(installedConfig, readSource(t, conffileSource)).file(defaultTenantPath, own).file(maskedState, "")

		r := reinstall(m)

		require.NoErrorf(t, r.err, "отключённый юнит — не отказ установки:\n%s", r.out)
		assert.Containsf(t, r.out, "не запущен: юнит отключён", "вывод называет причину — отключённый юнит:\n%s", r.out)
		assert.NotContainsf(t, r.out, "policy-rc.d", "а не запрет policy-rc.d:\n%s", r.out)
		assert.NotContainsf(t, r.out, "включён,", "и не называет отключённый юнит включённым:\n%s", r.out)
	})
	t.Run("порталов не осталось", func(t *testing.T) {
		m := newMaintainer(t).live().file(installedConfig, readSource(t, conffileSource)).file(maskedState, "")

		r := reinstall(m)

		require.NoErrorf(t, r.err, "повторная установка обязана пройти:\n%s", r.out)
		assert.Regexpf(t, hexKey, generatedKey(t, m), "без порталов повторная установка создаёт default, как первая")
		assert.Containsf(t, r.out, defaultTenantPath, "и называет файл ключа:\n%s", r.out)
	})
	// Сообщение об отказе велит завершить настройку dpkg --configure -a, а
	// dpkg передаёт ей ту же версию прежней настройки: маску уже снял unmask,
	// и без метки незавершённого старта повтор был бы апгрейдом с try-restart
	// — сервис не поднялся бы, и настройка прошла бы молча. Метка остаётся, а
	// юнит не маскирован: администратор, освободивший порт, может запустить
	// сервис и сам.
	t.Run("сервис не стартует, затем dpkg --configure -a", func(t *testing.T) {
		m := newMaintainer(t).live().with("SHIM_START_EXIT=1").file(installedConfig, readSource(t, conffileSource)).
			file(defaultTenantPath, own).file(maskedState, "")

		r := reinstall(m)

		require.Errorf(t, r.err, "отказ старта при повторной установке обязан провалить postinst:\n%s", r.out)
		for _, want := range []string{"не запустился", "journalctl -u bsetup-pushd", "dpkg --configure -a"} {
			assert.Containsf(t, r.out, want, "сообщение об отказе называет %q:\n%s", want, r.out)
		}
		assert.NoFileExistsf(t, m.path(maskedState), "юнит не маскирован — systemctl start администратора работает")
		assert.NotContainsf(t, r.systemdCalls(), "deb-systemd-helper mask "+unitName, "отказ юнит не маскирует")
		assert.DirExistsf(t, m.path(startPending), "метка незавершённого старта остаётся для повтора")

		r = reinstall(m.with("SHIM_START_EXIT=0"))

		require.NoErrorf(t, r.err, "повтор после исправления обязан пройти:\n%s", r.out)
		assert.Containsf(t, r.systemdCalls(), "deb-systemd-invoke start "+unitName,
			"повтор запускает сервис, а не try-restart")
		assert.Containsf(t, r.out, "установлен и запущен", "повтор говорит, что сервис работает:\n%s", r.out)
		assert.NoDirExistsf(t, m.path(startPending), "после старта метка снята: следующий апгрейд — try-restart")
	})
}
