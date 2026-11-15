package app

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/version"
)

// processConfig — процесс с одним слушателем маршрута pub. Реестр процессов
// задаётся строкой подключения: inspect читает его снаружи процесса, а два
// процесса случая обязаны видеть друг друга, и для этого реестр нужен общий, а
// не память каждого. Пустая строка — реестр в памяти процесса.
func processConfig(t *testing.T, presenceDSN string) config.Config {
	t.Helper()
	presence := `driver = "memory"`
	if presenceDSN != "" {
		presence = `driver = "sql"` + "\n" + `dsn = "` + presenceDSN + `"`
	}
	src := `
[server]
mode = "standalone"
shutdown_timeout = "5s"
[[tenant]]
id = "default"
key = "k"
[store]
driver = "memory"
[presence]
` + presence + `
[[listener]]
address = "127.0.0.1:0"
routes = ["pub"]
[log]
level = "info"
format = "json"
[observability]
address = "127.0.0.1:0"
`
	cfg, _, err := config.Parse([]byte(src), func(string) (string, bool) { return "", false })
	require.NoErrorf(t, err, "тестовый конфиг обязан быть валидным")
	return cfg
}

// registryRecords читает реестр процессов так же, как inspect -processes, —
// снаружи процесса, тем же драйвером присутствия, — и разбирает вывод на
// записи: поле записи — строка «ключ: значение», запись начинается с uid.
func registryRecords(t *testing.T, cfg config.Config) []map[string]string {
	t.Helper()
	var out bytes.Buffer
	err := Inspect(t.Context(), cfg, InspectOptions{Processes: true, Out: &out, Logger: discardLogger()})
	require.NoErrorf(t, err, "реестр процессов обязан читаться снаружи процесса, вывод: %q", out.String())

	var records []map[string]string
	for line := range strings.Lines(out.String()) {
		key, value, ok := strings.Cut(strings.TrimSpace(line), ": ")
		switch {
		case !ok || key == "процессы":
			continue
		case key == "uid":
			records = append(records, map[string]string{})
		case len(records) == 0:
			t.Fatalf("поле %q раньше первой записи, вывод: %q", key, out.String())
		}
		records[len(records)-1][key] = value
	}
	return records
}

// uidPrefix — начало uid процесса теста: <hostname>-<pid>- (ADR-0019).
func uidPrefix(t *testing.T) string {
	t.Helper()
	host, err := os.Hostname()
	require.NoErrorf(t, err, "hostname обязан читаться")
	return host + "-" + strconv.Itoa(os.Getpid()) + "-"
}

// Запущенный процесс виден в реестре процессов сразу, а не через период
// публикации: первая запись уходит в реестр до открытия портов (FR-40,
// cluster.js:88). Запись несёт версию сборки — в смешанном парке иначе не
// узнать, кто из процессов какой (NFR-30).
func TestProcessRegistryShowsThisProcess(t *testing.T) {
	cfg := processConfig(t, filepath.Join(t.TempDir(), "presence.db"))
	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	records := registryRecords(t, cfg)

	require.Lenf(t, records, 1, "живой процесс один — и запись в реестре обязана быть одна")
	assert.Equalf(t, version.String(), records[0]["версия"], "запись обязана нести версию сборки (NFR-30)")
	assert.Truef(t, strings.HasPrefix(records[0]["uid"], uidPrefix(t)),
		"uid обязан быть вида <hostname>-<pid>-<суффикс>, получен %q", records[0]["uid"])
	assert.Equalf(t, strconv.Itoa(os.Getpid()), records[0]["pid"], "запись обязана нести pid процесса")
	assert.Equalf(t, "нет", records[0]["кластер"], "шина local — это не кластер")

	cancel()
	require.NoError(t, waitDone(t, done))
}

// Запись в реестре — одна на процесс, сколько бы слушателей он ни поднял: у
// оригинала процесс публиковал запись на каждый сервер конфига (роль-порт), у
// нас слушатели одного процесса делят одну запись (FR-40).
func TestProcessRegistryHasOneRecordPerProcessAcrossListeners(t *testing.T) {
	cfg := processConfig(t, filepath.Join(t.TempDir(), "presence.db"))
	cfg.Listeners = append(cfg.Listeners, config.Listener{Address: "127.0.0.1:0", Routes: []string{config.RouteRest}})
	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	require.Lenf(t, logRecords(t, out.String(), "слушатель поднят"), 2, "процесс случая поднимает два слушателя")
	records := registryRecords(t, cfg)
	require.Lenf(t, records, 1, "запись в реестре обязана быть одна на процесс, а не на слушатель: %v", records)
	assert.Truef(t, strings.HasPrefix(records[0]["uid"], uidPrefix(t)),
		"запись обязана быть про этот процесс, получен uid %q", records[0]["uid"])

	cancel()
	require.NoError(t, waitDone(t, done))
}

// Два процесса с общим реестром присутствия видят друг друга: в реестре две
// записи с разными uid, и каждая несёт версию своей сборки (FR-40, NFR-30).
func TestProcessRegistryShowsEveryProcessOfSharedPresence(t *testing.T) {
	cfg := processConfig(t, filepath.Join(t.TempDir(), "presence.db"))

	for range 2 {
		out := &syncBuffer{}
		done, cancel := startRun(cfg, nil, out)
		defer func() {
			cancel()
			require.NoError(t, waitDone(t, done))
		}()
		waitStarted(t, out)
	}

	records := registryRecords(t, cfg)

	require.Lenf(t, records, 2, "оба процесса общего реестра обязаны быть в нём: %v", records)
	assert.NotEqualf(t, records[0]["uid"], records[1]["uid"], "процессы обязаны различаться идентификаторами (ADR-0019)")
	for _, r := range records {
		assert.Truef(t, strings.HasPrefix(r["uid"], uidPrefix(t)),
			"uid вида <hostname>-<pid>-<суффикс>, получен %q", r["uid"])
		assert.Equalf(t, version.String(), r["версия"], "запись %s обязана нести версию сборки (NFR-30)", r["uid"])
	}
}

// Присутствие каналов на живом процессе: канал, на котором никто не висит, в
// выдачу не попадает вовсе (FR-52).
func TestChannelStatsOnLiveListener(t *testing.T) {
	out := &syncBuffer{}
	done, cancel := startRun(processConfig(t, ""), nil, out)
	defer cancel()
	waitStarted(t, out)

	address := listenerAddress(t, out)
	resp, err := testClient(t).Get("http://" + address + "/bitrix/pub/?CHANNEL_ID=" +
		"aa000000000000000000000000000001")
	require.NoErrorf(t, err, "слушатель обязан принимать запрос присутствия каналов")
	body, err := io.ReadAll(resp.Body)
	require.NoErrorf(t, err, "тело ответа обязано читаться")
	require.NoError(t, resp.Body.Close())

	assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"), "Content-Type у GET /pub/ — text/plain (§1.4)")
	assert.Equalf(t, `{"infos":[]}`, string(body), "офлайн-канал в выдачу не попадает вовсе")

	cancel()
	require.NoError(t, waitDone(t, done))
}
