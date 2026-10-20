package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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

// statConfig — процесс с одним слушателем маршрута stat. Присутствие задаётся
// строкой подключения: два процесса случая обязаны видеть друг друга, а для
// этого им нужен общий реестр, а не память каждого.
func statConfig(t *testing.T, presenceDSN string) config.Config {
	t.Helper()
	presence := `driver = "memory"`
	if presenceDSN != "" {
		presence = `driver = "sql"` + "\n" + `dsn = "` + presenceDSN + `"`
	}
	src := `
[server]
mode = "standalone"
shutdown_timeout = "5s"
[security]
key = "k"
[store]
driver = "memory"
[presence]
` + presence + `
[[listener]]
address = "127.0.0.1:0"
routes = ["stat", "pub"]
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

// serverStat читает ответ /server-stat/ и разбирает его как массив записей.
func serverStat(t *testing.T, address string) []map[string]any {
	t.Helper()
	resp, err := testClient(t).Get("http://" + address + "/server-stat/") //nolint:noctx // адрес свой, слушатель тестовый
	require.NoErrorf(t, err, "слушатель обязан принимать запрос статистики")
	defer func() { require.NoError(t, resp.Body.Close()) }()

	require.Equalf(t, http.StatusOK, resp.StatusCode, "статистика процессов обязана отдаваться успехом")
	assert.Equalf(t, "text/plain", resp.Header.Get("Content-Type"),
		"Content-Type у /server-stat/ — text/plain, несмотря на JSON в теле (§9.2)")

	raw, err := io.ReadAll(resp.Body)
	require.NoErrorf(t, err, "тело ответа обязано читаться")

	var records []map[string]any
	require.NoErrorf(t, json.Unmarshal(raw, &records), "тело обязано быть массивом записей, получено %q", raw)
	return records
}

// Запущенный процесс виден в собственной выдаче /server-stat/ сразу, а не через
// период публикации: первая запись уходит в реестр до открытия портов (FR-40,
// cluster.js:88).
func TestServerStatShowsThisProcess(t *testing.T) {
	out := &syncBuffer{}
	done, cancel := startRun(statConfig(t, ""), nil, out)
	defer cancel()
	waitStarted(t, out)

	records := serverStat(t, listenerAddress(t, out))

	require.Lenf(t, records, 1, "живой процесс один — и запись обязана быть одна на процесс, а не на слушатель")
	assert.Equalf(t, version.String(), records[0]["version"],
		"запись обязана нести версию сборки (NFR-30)")

	host, err := os.Hostname()
	require.NoErrorf(t, err, "hostname обязан читаться")
	uid, _ := records[0]["processUniqueId"].(string)
	assert.Truef(t, strings.HasPrefix(uid, host+"-"+strconv.Itoa(os.Getpid())+"-"),
		"uid обязан быть вида <hostname>-<pid>-<суффикс>, получен %q", uid)
	assert.Equalf(t, float64(os.Getpid()), records[0]["pid"], "запись обязана нести pid процесса")
	assert.Equalf(t, false, records[0]["clusterMode"],
		"шина local — это не кластер (§9.2)")

	cancel()
	require.NoError(t, waitDone(t, done))
}

// Запись в выдаче — одна на процесс, сколько бы слушателей ни отдавали
// /server-stat/: у оригинала процесс публиковал запись на каждый сервер
// конфига (роль-порт), у нас слушатели одного процесса делят одну запись
// (FR-40, docs/compatibility.md §9.2). Каждый слушатель отвечает тем же
// массивом из одной записи.
func TestServerStatHasOneRecordPerProcessAcrossListeners(t *testing.T) {
	cfg := statConfig(t, "")
	cfg.Listeners = append(cfg.Listeners, config.Listener{Address: "127.0.0.1:0", Routes: []string{config.RouteStat}})
	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)

	listeners := logRecords(t, out.String(), "слушатель поднят")
	require.Lenf(t, listeners, 2, "процесс случая поднимает два слушателя с маршрутом stat")
	var uids []string
	for _, rec := range listeners {
		address, _ := rec["address"].(string)
		records := serverStat(t, address)
		require.Lenf(t, records, 1, "слушатель %s обязан отдавать одну запись на процесс, а не на слушатель", address)
		uid, _ := records[0]["processUniqueId"].(string)
		uids = append(uids, uid)
	}
	assert.Equalf(t, uids[0], uids[1], "оба слушателя отдают запись одного и того же процесса")

	cancel()
	require.NoError(t, waitDone(t, done))
}

// Два процесса с общим реестром присутствия видят друг друга: в выдаче любого
// из них две записи с разными uid (FR-40).
func TestServerStatShowsEveryProcessOfSharedPresence(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "presence.db")

	outs := make([]*syncBuffer, 2)
	for i := range outs {
		outs[i] = &syncBuffer{}
		done, cancel := startRun(statConfig(t, dsn), nil, outs[i])
		defer func() {
			cancel()
			require.NoError(t, waitDone(t, done))
		}()
		waitStarted(t, outs[i])
	}

	for i, out := range outs {
		t.Run(fmt.Sprintf("процесс %d", i+1), func(t *testing.T) {
			records := serverStat(t, listenerAddress(t, out))

			require.Lenf(t, records, 2, "оба процесса общего реестра обязаны быть в выдаче")
			first, _ := records[0]["processUniqueId"].(string)
			second, _ := records[1]["processUniqueId"].(string)
			assert.NotEqualf(t, first, second, "процессы обязаны различаться идентификаторами (ADR-0019)")
		})
	}
}

// Присутствие каналов на живом процессе: канал, на котором никто не висит, в
// выдачу не попадает вовсе (FR-52).
func TestChannelStatsOnLiveListener(t *testing.T) {
	out := &syncBuffer{}
	done, cancel := startRun(statConfig(t, ""), nil, out)
	defer cancel()
	waitStarted(t, out)

	address := listenerAddress(t, out)
	resp, err := testClient(t).Get("http://" + address + "/bitrix/pub/?CHANNEL_ID=" + //nolint:noctx // адрес свой, слушатель тестовый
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
