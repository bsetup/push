package app

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Окружение при перечитывании (ADR-0070): окружение работающего процесса
// снаружи не меняется, поэтому процесс держит снимок переменных BSPUSH_, а
// свежее приносит подкоманда reload файлом в RUNTIME_DIRECTORY.

// Переменная арендатора, переданная подкомандой reload, действует после
// SIGHUP: снимок окружения заменён переданным, и clientId портала — новый.
func TestHangupAppliesTenantEnvFromHandoff(t *testing.T) {
	p := startReloadable(t, []string{"BSPUSH_TENANT_B_CLIENT_ID=client-old"}, "config.toml", reloadMain,
		"tenants.d/a.toml", portalFile("a"), "tenants.d/b.toml", portalFile("b"))

	rec := p.handOff("BSPUSH_TENANT_B_CLIENT_ID=client-new")

	require.Equalf(t, reloadApplied, rec["msg"], "перечитывание обязано примениться: %v", rec)
	assert.Equalf(t, true, rec["handoff"], "запись говорит, что окружение передано")
	assert.Equalf(t, http.StatusOK, p.publish("client-new"), "переданная переменная арендатора действует")
	assert.Equalf(t, http.StatusBadRequest, p.publish("client-old"), "прежнее значение больше не действует")
	assert.NoFileExistsf(t, p.handoffPath(), "прочитанная передача удаляется")
}

// Голый SIGHUP — kill -HUP или docker kill -s HUP — перечитывает файлы с
// действующим снимком окружения, а не с окружением процесса и не без
// окружения вовсе: переменная, заданная при старте, продолжает действовать.
// В окружении самого теста её нет, и чтение окружения процесса её потеряло бы.
func TestHangupWithoutHandoffKeepsCurrentEnvironment(t *testing.T) {
	p := startReloadable(t, []string{"BSPUSH_TENANT_B_CLIENT_ID=client-env"}, "config.toml", reloadMain,
		"tenants.d/a.toml", portalFile("a"), "tenants.d/b.toml", portalFile("b"))

	rec := p.hangup()

	require.Equalf(t, reloadApplied, rec["msg"], "перечитывание обязано примениться: %v", rec)
	assert.Equalf(t, false, rec["handoff"], "запись говорит, что окружение не передавалось")
	assert.Equalf(t, http.StatusOK, p.publish("client-env"), "переменная снимка действует и после перечитывания")
}

// Общая переменная BSPUSH_, изменённая в переданном окружении, не
// применяется, но и не молчит: предупреждение называет её раздел.
func TestHangupWarnsAboutChangedGlobalEnv(t *testing.T) {
	p := startReloadable(t, nil, "config.toml", reloadMain,
		"tenants.d/a.toml", portalFile("a"), "tenants.d/b.toml", portalFile("b"))

	p.handOff("BSPUSH_LOG_LEVEL=debug")

	warned := p.records(restartRequired)
	require.Lenf(t, warned, 1, "предупреждение «нужен перезапуск» обязано прийти, журнал: %s", p.out.String())
	assert.Equalf(t, []string{"log"}, stringsOf(warned[0]["sections"]), "предупреждение называет раздел переменной")
}

// Передача, оставшаяся от прошлого запуска, удаляется при старте: окружение,
// переданное прошлому процессу, этому никто не передавал, и первый же SIGHUP
// иначе применил бы его.
// Так же удаляются забранная, но не удалённая упавшим процессом передача и
// временный файл подкоманды reload, упавшей посреди записи.
func TestStaleHandoffIsRemovedAtStart(t *testing.T) {
	p := newReloadable(t, nil, "config.toml", reloadMain,
		"tenants.d/a.toml", portalFile("a"), "tenants.d/b.toml", portalFile("b"))
	stale := []string{p.handoffPath(), p.handoffPath() + takenSuffix, filepath.Join(p.runtime, ".reload.json-123")}
	for _, path := range stale {
		require.NoErrorf(t, os.WriteFile(path, []byte(`{"BSPUSH_TENANT_B_CLIENT_ID":"client-stale"}`), 0o600),
			"остаток %s записывается", path)
	}

	p.start()

	entries, err := os.ReadDir(p.runtime)
	require.NoErrorf(t, err, "каталог передачи читается")
	assert.Emptyf(t, entries, "остатки передачи удаляются при старте: %v", entries)
	assert.Lenf(t, p.records("передача окружения прошлого запуска удалена"), len(stale),
		"удаление каждого остатка оставляет запись, журнал: %s", p.out.String())
}

// Подкоманда reload сразу за стартом: передача свежая, и SIGHUP уже ждёт в
// буфере, когда процесс проверяет остатки. Её не удаляют — её забирает
// перечитывание, и переданное окружение действует.
func TestStartupHangupKeepsFreshHandoff(t *testing.T) {
	p := newReloadable(t, nil, "config.toml", reloadMain,
		"tenants.d/a.toml", portalFile("a"), "tenants.d/b.toml", portalFile("b"))
	require.NoErrorf(t, HandOff(p.runtime, []string{"BSPUSH_TENANT_B_CLIENT_ID=client-new"}, func() error {
		p.hangups <- syscall.SIGHUP
		return nil
	}), "передача окружения записывается")

	p.start()

	require.Eventuallyf(t, func() bool { return len(p.records(reloadApplied)) == 1 }, 3*time.Second,
		5*time.Millisecond, "SIGHUP старта обязан обработаться, журнал: %s", p.out.String())
	assert.Equalf(t, true, p.records(reloadApplied)[0]["handoff"], "окружение взято из свежей передачи")
	assert.Equalf(t, http.StatusOK, p.publish("client-new"), "переданное окружение действует")
}

// Битая передача — переменная вне BSPUSH_ — отвергает перечитывание
// целиком, записью error и счётчиком; сама передача удаляется, чтобы второй
// SIGHUP не споткнулся о неё же.
func TestBrokenHandoffIsRefused(t *testing.T) {
	p := startReloadable(t, nil, "config.toml", reloadMain,
		"tenants.d/a.toml", portalFile("a"), "tenants.d/b.toml", portalFile("b"))
	require.NoErrorf(t, os.WriteFile(p.handoffPath(), []byte(`{"PATH":"/usr/bin"}`), fs.FileMode(0o600)),
		"передача записывается")

	rec := p.hangup()

	require.Equalf(t, reloadRefused, rec["msg"], "битая передача обязана отвергать перечитывание: %v", rec)
	assert.Containsf(t, rec["error"], `"PATH"`, "отказ называет переменную: %v", rec)
	assert.NoFileExistsf(t, p.handoffPath(), "битая передача удаляется")
	assert.Containsf(t, p.metric(), `bsetup_push_config_reloads_total{result="refused"} 1`, "отказ считается")
}

// Отвергнутое перечитывание снимок окружения не меняет: переданное в нём
// окружение не становится действующим, и следующий голый SIGHUP идёт с
// прежним — с ним набор применяется, и прежний clientId портала действует.
func TestRefusedReloadKeepsEnvironmentSnapshot(t *testing.T) {
	p := startReloadable(t, []string{"BSPUSH_TENANT_B_CLIENT_ID=client-old"}, "config.toml", reloadMain,
		"tenants.d/a.toml", portalFile("a"), "tenants.d/b.toml", portalFile("b"))
	refused := p.handOff("BSPUSH_TENANT_B_CLIENT_ID=client-new", "BSPUSH_TENANT_B_KEY=CHANGE-ME")
	require.Equalf(t, reloadRefused, refused["msg"], "ключ-плейсхолдер обязан отвергать перечитывание: %v", refused)

	rec := p.hangup()

	require.Equalf(t, reloadApplied, rec["msg"], "голый SIGHUP идёт с прежним снимком и применяется: %v", rec)
	assert.Equalf(t, http.StatusOK, p.publish("client-old"), "действует clientId прежнего снимка")
	assert.Equalf(t, http.StatusBadRequest, p.publish("client-new"), "clientId отвергнутой передачи не действует")
}

// Остаток передачи, который не удалить, — запись error при старте, а не
// молчание: перечитывание о него споткнётся. Каталог с файлом на месте
// reload.json не удаляется вызовом удаления файла.
func TestStaleHandoffThatCannotBeRemovedIsLogged(t *testing.T) {
	p := newReloadable(t, nil, "config.toml", reloadMain,
		"tenants.d/a.toml", portalFile("a"), "tenants.d/b.toml", portalFile("b"))
	require.NoErrorf(t, os.MkdirAll(filepath.Join(p.handoffPath(), "inner"), 0o700), "каталог на месте передачи")

	p.start()

	found := p.records("передача окружения прошлого запуска не удалена")
	require.Lenf(t, found, 1, "неудалённый остаток обязан оставить запись, журнал: %s", p.out.String())
	assert.Equalf(t, "ERROR", found[0]["level"], "неудалённый остаток — запись error")
}
