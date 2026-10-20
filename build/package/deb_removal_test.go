package packaging

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPrermStopsTheServiceOnRemovalButNotOnUpgrade(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	body := string(readTree(t, dest, "/DEBIAN/prerm"))

	assert.Containsf(t, caseBranch(t, body, "remove"), "deb-systemd-invoke stop",
		"перед удалением пакета сервис обязан быть остановлен")
	assert.NotContainsf(t, caseBranch(t, body, "upgrade"), "stop",
		"на апгрейде остановка лишняя: новый бинарь подхватывает try-restart из postinst")
}

// П10-08: автозапуск снимается в prerm, пока файл юнита ещё на месте. В
// postrm его уже нет, и disable печатал «Failed to disable unit:
// Unit file bsetup-pushd.service does not exist» на каждом удалении и purge.
func TestAutostartIsDroppedWhileTheUnitFileStillExists(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	prerm := commands(string(readTree(t, dest, "/DEBIAN/prerm")))
	postrm := commands(string(readTree(t, dest, "/DEBIAN/postrm")))

	assert.Containsf(t, caseBranch(t, prerm, "remove"), "systemctl disable",
		"автозапуск снимается при удалении пакета — в prerm, пока юнит существует")
	assert.NotContainsf(t, caseBranch(t, prerm, "deconfigure"), "disable",
		"deconfigure — не удаление: после него пакет настраивают снова")
	assert.NotContainsf(t, postrm, "disable",
		"в postrm файла юнита уже нет — disable только шумит в выводе dpkg")
}

func TestPostrmKeepsDataOnRemoveAndDropsItOnPurge(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	body := string(readTree(t, dest, "/DEBIAN/postrm"))

	purge := caseBranch(t, body, "purge")
	for _, dir := range []string{stateDir, logDir} {
		assert.Containsf(t, purge, dir, "purge обязан убрать %s — иначе «полное удаление» оставляет данные", dir)
	}

	remove := caseBranch(t, body, "remove")
	for _, dir := range []string{stateDir, logDir} {
		assert.NotContainsf(t, remove, dir,
			"remove обязан оставить %s: пакет снимают и ставят обратно, а история переписки не одноразовая", dir)
	}

	// Учётную запись не удаляем: за ней могут остаться файлы вне каталогов
	// пакета, и удаление uid отдало бы их следующему системному пользователю.
	for _, forbidden := range []string{"deluser", "userdel", "delgroup", "groupdel"} {
		assert.NotContainsf(t, body, forbidden, "postrm не вправе удалять учётную запись: найдено %q", forbidden)
	}
}
