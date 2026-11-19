package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04), не выбор проекта
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Подкоманда reload — команда ExecReload юнита (FR-57, ADR-0070): проверяет
// набор файлов со свежим окружением, оставляет снимок переменных BSPUSH_ в
// RUNTIME_DIRECTORY и шлёт SIGHUP процессу MAINPID.

// killSpy — шпион сигнала: запоминает, кому и что послано, и отвечает err.
type killSpy struct {
	calls []string
	err   error
}

func (s *killSpy) kill(pid int, sig syscall.Signal) error {
	s.calls = append(s.calls, fmt.Sprintf("%d %s", pid, sig))
	return s.err
}

// unitEnvironment задаёт переменные, которые systemd даёт команде ExecReload:
// каталог передачи и номер процесса serve. Возвращает каталог.
func unitEnvironment(t *testing.T, pid string) string {
	t.Helper()
	isolateEnvironment(t)
	dir := t.TempDir()
	t.Setenv("RUNTIME_DIRECTORY", dir)
	t.Setenv("MAINPID", pid)
	return dir
}

// Битый набор файлов reload отвергает до сигнала: systemctl reload
// показывает ошибку, а serve продолжает работать с действующей конфигурацией
// и ничего не узнаёт.
func TestReloadCommandRefusesBrokenConfigWithoutSignalling(t *testing.T) {
	dir := unitEnvironment(t, "4242")
	path := writeConfig(t, "[[tenant]\nid = \"default\"\n")
	spy := &killSpy{}
	var out, errOut bytes.Buffer

	code := reloadWith([]string{"-config", path}, &out, &errOut, spy.kill)

	require.Equalf(t, exitFail, code, "битая конфигурация обязана отвергаться, stderr: %q", errOut.String())
	assert.Emptyf(t, spy.calls, "отказ проверки сигнала не посылает")
	assert.NoFileExistsf(t, filepath.Join(dir, "reload.json"), "отказ проверки окружения не передаёт")
	assert.Containsf(t, errOut.String(), path, "отказ называет файл: %q", errOut.String())
}

// Вне ExecReload — без MAINPID — reload отказывает и называет, откуда его
// запускать: сигнал некому слать, а снимок, оставленный без сигнала,
// подхватил бы чужой SIGHUP.
func TestReloadCommandWithoutMainPIDIsRefused(t *testing.T) {
	dir := unitEnvironment(t, "")
	require.NoErrorf(t, os.Unsetenv("MAINPID"), "снять MAINPID")
	path := writeConfig(t, oneTenant+"[store]\ndriver = \"memory\"\n")
	var out, errOut bytes.Buffer

	code := run([]string{"reload", "-config", path}, &out, &errOut)

	require.Equalf(t, exitFail, code, "reload без MAINPID обязан отказывать, stdout: %q", out.String())
	assert.Containsf(t, errOut.String(), "ExecReload", "отказ называет, откуда запускать reload: %q", errOut.String())
	assert.Containsf(t, errOut.String(), "MAINPID", "отказ называет переменную: %q", errOut.String())
	assert.NoFileExistsf(t, filepath.Join(dir, "reload.json"), "без процесса окружение не передаётся")
}

// Без годного MAINPID или без RUNTIME_DIRECTORY reload отказывает до записи
// и до сигнала. Ноль и отрицательный номер — не процесс: kill(0) и kill(-1)
// шлют сигнал группе процессов, а kill(-1) от root — каждому процессу машины.
func TestReloadCommandRefusesBadUnitEnvironmentWithoutSignalling(t *testing.T) {
	cases := map[string]struct{ pid, dir string }{
		"MAINPID = 0":           {pid: "0"},
		"MAINPID = -1":          {pid: "-1"},
		"MAINPID не число":      {pid: "abc"},
		"MAINPID нет":           {pid: ""},
		"RUNTIME_DIRECTORY нет": {pid: "4242", dir: "unset"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := unitEnvironment(t, c.pid)
			if c.pid == "" {
				require.NoErrorf(t, os.Unsetenv("MAINPID"), "снять MAINPID")
			}
			if c.dir == "unset" {
				require.NoErrorf(t, os.Unsetenv("RUNTIME_DIRECTORY"), "снять RUNTIME_DIRECTORY")
			}
			path := writeConfig(t, oneTenant+"[store]\ndriver = \"memory\"\n")
			spy := &killSpy{}
			var out, errOut bytes.Buffer

			code := reloadWith([]string{"-config", path}, &out, &errOut, spy.kill)

			require.Equalf(t, exitFail, code, "%s: reload обязан отказывать, stderr: %q", name, errOut.String())
			assert.Emptyf(t, spy.calls, "%s: сигнал не посылается", name)
			assert.NoFileExistsf(t, filepath.Join(dir, "reload.json"), "%s: окружение не передаётся", name)
		})
	}
}

// Если сигнал не дошёл (процесса MAINPID уже нет), снимок не остаётся: его
// подхватил бы следующий SIGHUP, посланный не подкомандой reload.
func TestReloadCommandRemovesHandoffWhenSignalFails(t *testing.T) {
	dir := unitEnvironment(t, "4242")
	path := writeConfig(t, oneTenant+"[store]\ndriver = \"memory\"\n")
	spy := &killSpy{err: syscall.ESRCH}
	var out, errOut bytes.Buffer

	code := reloadWith([]string{"-config", path}, &out, &errOut, spy.kill)

	require.Equalf(t, exitFail, code, "недошедший сигнал — отказ, stderr: %q", errOut.String())
	assert.Lenf(t, spy.calls, 1, "сигнал пытались послать")
	entries, err := os.ReadDir(dir)
	require.NoErrorf(t, err, "каталог передачи читается")
	assert.Emptyf(t, entries, "после недошедшего сигнала в каталоге передачи ничего нет: %v", entries)
}

// Снимок окружения (переменные BSPUSH_ и только они) ложится в reload.json с
// правами 0600, потому что в нём ключи арендаторов. Запись атомарна: старый
// файл заменён целиком, временного рядом не осталось. Сигнал — SIGHUP
// процессу MAINPID.
func TestReloadCommandWritesPrivateHandoffAtomically(t *testing.T) {
	dir := unitEnvironment(t, "4242")
	require.NoErrorf(t, os.WriteFile(filepath.Join(dir, "reload.json"), []byte(`{"BSPUSH_OLD":"x"}`), 0o600),
		"прежний снимок записывается")
	t.Setenv("BSPUSH_TENANT_DEFAULT_KEY", "ключ-из-окружения")
	path := writeConfig(t, "[[tenant]]\nid = \"default\"\n[store]\ndriver = \"memory\"\n")
	spy := &killSpy{}
	var out, errOut bytes.Buffer

	code := reloadWith([]string{"-config", path}, &out, &errOut, spy.kill)

	require.Zerof(t, code, "reload обязан проходить, stderr: %q", errOut.String())
	assert.Equalf(t, []string{"4242 " + syscall.SIGHUP.String()}, spy.calls, "SIGHUP уходит процессу MAINPID")
	entries, err := os.ReadDir(dir)
	require.NoErrorf(t, err, "каталог передачи читается")
	require.Lenf(t, entries, 1, "в каталоге только снимок, без временного файла: %v", entries)
	info, err := entries[0].Info()
	require.NoErrorf(t, err, "снимок описывается")
	assert.Equalf(t, fs.FileMode(0o600), info.Mode().Perm(), "снимок читает только владелец")
	body, err := os.ReadFile(filepath.Join(dir, "reload.json"))
	require.NoErrorf(t, err, "снимок читается")
	var env map[string]string
	require.NoErrorf(t, json.Unmarshal(body, &env), "снимок — объект JSON")
	assert.Equalf(t, map[string]string{"BSPUSH_TENANT_DEFAULT_KEY": "ключ-из-окружения"}, env,
		"снимок — переменные BSPUSH_ окружения reload, и только они")
}

// systemctl reload под настоящим сигналом: serve запущен с одним ключом
// арендатора, reload со свежим окружением передаёт другой, и подписка,
// подписанная новым ключом, принимается работающим процессом без перезапуска.
// Журнал serve и вывод reload нового ключа не содержат (NFR-22).
func TestReloadCommandHandsNewTenantKeyToRunningServe(t *testing.T) {
	runtime := unitEnvironment(t, "")
	root := writeTree(t, "config.toml", reloadServeMain, "tenants.d/default.toml", "[[tenant]]\nid = \"default\"\n")
	path := filepath.Join(root, "config.toml")
	p := startServe(t, path, "RUNTIME_DIRECTORY="+runtime, "BSPUSH_TENANT_DEFAULT_KEY=старый-ключ")
	t.Setenv("MAINPID", strconv.Itoa(p.cmd.Process.Pid))
	t.Setenv("BSPUSH_TENANT_DEFAULT_KEY", "новый-ключ")
	var out, errOut bytes.Buffer

	code := run([]string{"reload", "-config", path}, &out, &errOut)

	require.Zerof(t, code, "reload обязан проходить, stderr: %q", errOut.String())
	p.eventually(t, func() bool { return strings.Contains(p.out.String(), "конфигурация перечитана") },
		5*time.Second, "serve обязан перечитать конфигурацию")
	assert.Equalf(t, true, p.field(t, "конфигурация перечитана", "handoff"), "окружение передано reload")
	assert.Equalf(t, []any{"default"}, p.field(t, "конфигурация перечитана", "changed"),
		"запись называет арендатора со сменённым ключом")
	assert.NotContainsf(t, p.out.String()+out.String()+errOut.String(), "новый-ключ",
		"ключ не попадает ни в журнал serve, ни в вывод reload (NFR-22)")
	conn, _, err := websocket.Dial(t.Context(), "ws://"+p.record(t, "слушатель поднят", "address")+
		"/bitrix/subws/?CHANNEL_ID="+signedChannel("новый-ключ"), nil)
	require.NoErrorf(t, err, "апгрейд обязан проходить")
	t.Cleanup(func() { _ = conn.CloseNow() })
	metrics := p.record(t, "служебный слушатель поднят", "address")
	p.eventually(t, func() bool {
		return strings.Contains(metricsBody(metrics), `bsetup_push_connections{transport="websocket"} 1`)
	}, 5*time.Second, "подписка, подписанная новым ключом, обязана встать в реестр")
}

// signedChannel — канал, подписанный ключом key по HMAC-SHA1 (FR-04).
func signedChannel(key string) string {
	const id = "aa000000000000000000000000000001"
	mac := hmac.New(sha1.New, []byte(key))
	mac.Write([]byte(id))
	return id + "." + hex.EncodeToString(mac.Sum(nil))
}

// metricsBody — выдача /metrics служебного слушателя address без утверждений:
// ею пользуется условие ожидания, а оно исполняется не в горутине теста.
func metricsBody(address string) string {
	resp, err := http.Get("http://" + address + "/metrics")
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// Битую пару TLS reload отвергает до сигнала, как config: хук certbot видит
// отказ кодом systemctl reload, а работающий процесс сигнала не получает и
// продолжает с действующей парой (ADR-0077).
func TestReloadCommandRefusesBrokenPairWithoutSignalling(t *testing.T) {
	dir := unitEnvironment(t, "4242")
	cert, key := tlsFiles(t)
	path := writeConfig(t, oneTenant+"[store]\ndriver = \"memory\"\n[[listener]]\naddress = \"127.0.0.1:0\"\n"+
		"routes = [\"sub\"]\n[listener.tls]\ncert_file = \""+cert+"\"\nkey_file = \""+key+"\"\n")
	require.NoError(t, os.WriteFile(cert, []byte("не PEM"), 0o600))
	spy := &killSpy{}
	var out, errOut bytes.Buffer

	code := reloadWith([]string{"-config", path}, &out, &errOut, spy.kill)

	require.Equalf(t, exitFail, code, "битая пара обязана отвергаться, stderr: %q", errOut.String())
	assert.Emptyf(t, spy.calls, "отказ проверки сигнала не посылает")
	assert.NoFileExistsf(t, filepath.Join(dir, "reload.json"), "отказ проверки окружения не передаёт")
	assert.Containsf(t, errOut.String(), "listener[0].tls", "отказ называет слушателя: %q", errOut.String())
}
