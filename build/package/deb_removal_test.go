package packaging

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// prerm останавливает сервис перед снятием пакета (remove) и перед
// деконфигурацией ради конфликтующего пакета (deconfigure), а на апгрейде не
// трогает: новый бинарь подхватывает try-restart из postinst, и подписчики
// переживают замену одним разрывом соединения вместо двух.
func TestPrermStopsTheServiceOnRemovalButNotOnUpgrade(t *testing.T) {
	stop := []string{"deb-systemd-invoke stop " + unitName}
	for name, c := range map[string]struct {
		args []string
		want []string
	}{
		"remove":         {[]string{"remove"}, stop},
		"deconfigure":    {[]string{"deconfigure", "in-favour", "other", "1.0"}, stop},
		"upgrade":        {[]string{"upgrade", "0.0.2"}, nil},
		"failed-upgrade": {[]string{"failed-upgrade", "0.0.1", "0.0.2"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMaintainer(t).live()

			r := m.run("prerm", c.args...)

			require.NoErrorf(t, r.err, "prerm %s обязан пройти:\n%s", name, r.out)
			assert.Equalf(t, c.want, r.systemdCalls(), "prerm %s: остановка — только перед снятием пакета", name)
		})
	}
}

// Автозапуск ведёт deb-systemd-helper по правилам dh_installsystemd, а не
// systemctl disable: удаление маскирует юнит — ссылки автозапуска остаются, и
// повторная установка возвращает его, если администратор не снимал его сам, —
// вычистка снимает ссылки и состояние. systemctl disable в prerm снимал и
// включение, сделанное администратором, а в postrm файла юнита уже нет.
func TestUnitStateFollowsDhInstallsystemdOnRemoval(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	prerm := commands(string(readTree(t, dest, "/DEBIAN/prerm")))
	postrm := commands(string(readTree(t, dest, "/DEBIAN/postrm")))

	for name, body := range map[string]string{"prerm": prerm, "postrm": postrm} {
		assert.NotContainsf(t, body, "disable", "%s не снимает автозапуск systemctl disable", name)
	}
	assert.Containsf(t, caseBranch(t, postrm, "remove"), "deb-systemd-helper mask "+unitName,
		"удаление маскирует юнит: ссылки остаются для повторной установки")
	purge := caseBranch(t, postrm, "purge")
	assert.Containsf(t, purge, "deb-systemd-helper purge "+unitName, "вычистка снимает ссылки и состояние юнита")
	assert.Containsf(t, purge, "deb-systemd-helper unmask "+unitName, "и маску, поставленную удалением")
}

func TestPostrmKeepsDataOnRemoveAndDropsItOnPurge(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	body := string(readTree(t, dest, "/DEBIAN/postrm"))

	purge := caseBranch(t, body, "purge")
	for _, dir := range []string{stateDir, logDir, etcConfD, etcTenantsD} {
		assert.Containsf(t, purge, dir, "purge обязан убрать %s — иначе «полное удаление» оставляет данные и ключи", dir)
	}

	remove := caseBranch(t, body, "remove")
	for _, dir := range []string{stateDir, logDir, etcConfD, etcTenantsD} {
		assert.NotContainsf(t, remove, dir,
			"remove обязан оставить %s: пакет снимают и ставят обратно, а история и порталы не одноразовые", dir)
	}

	// Учётную запись не удаляем: за ней могут остаться файлы вне каталогов
	// пакета, и удаление uid отдало бы их следующему системному пользователю.
	for _, forbidden := range []string{"deluser", "userdel", "delgroup", "groupdel"} {
		assert.NotContainsf(t, body, forbidden, "postrm не вправе удалять учётную запись: найдено %q", forbidden)
	}
}

// Вычистка удаляет каталоги фрагментов и порталов — с ключами — и состояние
// юнита: ссылки и маску deb-systemd-helper. /etc/default/bsetup-pushd пакет
// не ставит и не трогает: его заводил администратор, и вычистка пакета —
// не повод терять его файл. Порядок — purge, затем unmask, как у
// dh_installsystemd.
func TestPostrmPurgeRemovesConfDirsAndUnitState(t *testing.T) {
	m := newMaintainer(t).live().
		file(etcConfD+"/50-log.toml", "[log]\nlevel = \"warn\"\n").
		file(defaultTenantPath, defaultTenantFile(testKey)).
		file(installedEnv, "BSPUSH_LOG_LEVEL=debug\n").
		file(stateDir+"/store.db", "база")

	r := m.run("postrm", "purge")

	require.NoErrorf(t, r.err, "postrm purge обязан пройти:\n%s", r.out)
	for _, dir := range []string{etcConfD, etcTenantsD, stateDir, "/etc/bsetup-pushd"} {
		assert.NoDirExistsf(t, m.path(dir), "вычистка удаляет %s", dir)
	}
	assert.FileExistsf(t, m.path(installedEnv), "/etc/default/bsetup-pushd администратора вычистка не трогает")
	assert.Equalf(t, []string{
		"deb-systemd-helper purge " + unitName,
		"deb-systemd-helper unmask " + unitName,
		"systemctl daemon-reload",
	}, r.systemdCalls(), "ссылки и состояние снимаются, маска — после них")
}

// Удаление без вычистки оставляет фрагменты, порталы и данные и маскирует
// юнит — и без живого systemd: ссылки ведёт deb-systemd-helper.
func TestPostrmRemoveMasksTheUnitAndKeepsConfiguration(t *testing.T) {
	m := newMaintainer(t).file(defaultTenantPath, defaultTenantFile(testKey)).file(stateDir+"/store.db", "база")

	r := m.run("postrm", "remove")

	require.NoErrorf(t, r.err, "postrm remove обязан пройти:\n%s", r.out)
	assert.FileExistsf(t, m.path(defaultTenantPath), "портал с ключом остаётся до вычистки")
	assert.FileExistsf(t, m.path(stateDir+"/store.db"), "история остаётся до вычистки")
	assert.Equalf(t, []string{"deb-systemd-helper mask " + unitName}, r.systemdCalls(),
		"без живого systemd — только маска deb-systemd-helper")
}

// Файлы, которые администратор положил в /etc/bsetup-pushd сам, — пару TLS в
// tls/, как советует deployment.md §8.4, — вычистка оставляет вместе с
// каталогом и не отказывает: rmdir непустого каталога под set -e провалил
// бы dpkg -P.
func TestPostrmPurgeKeepsAdminFilesNextToTheConfig(t *testing.T) {
	const cert = "/etc/bsetup-pushd/tls/cert.pem"
	m := newMaintainer(t).live().file(defaultTenantPath, defaultTenantFile(testKey)).file(cert, "сертификат")

	r := m.run("postrm", "purge")

	require.NoErrorf(t, r.err, "postrm purge с файлами администратора обязан пройти:\n%s", r.out)
	assert.FileExistsf(t, m.path(cert), "пара TLS администратора остаётся")
	for _, dir := range []string{etcConfD, etcTenantsD} {
		assert.NoDirExistsf(t, m.path(dir), "вычистка удаляет %s и рядом с файлами администратора", dir)
	}
}
