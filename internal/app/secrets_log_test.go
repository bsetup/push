package app

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04)
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Секреты не попадают в журнал ни на одном уровне (NFR-22) — и на debug, где
// пишется больше всего: отказы запросов с причинами, повторы подключения
// драйверов, сообщения go-redis. Процесс идёт с ключом и диагностическим
// ключом подписи и с паролями в строках подключения шины и присутствия к
// недоступным сервисам — так драйверы пишут об отказах подключения, — и
// обслуживает запросы на всех маршрутах, включая отказы. Ни одна запись не
// несёт ни ключа, ни пароля, ни в каком виде.
func TestSecretsStayOutOfDebugLog(t *testing.T) {
	const (
		key           = "signing-key-NFR22-main"
		testKey       = "signing-key-NFR22-diagnostic"
		redisPassword = "RedisNFR22Secret"
		pgPassword    = "PgNFR22Secret"
	)
	src := `
[server]
mode = "single"
shutdown_timeout = "5s"
[security]
key = "` + key + `"
test_key = "` + testKey + `"
[store]
driver = "memory"
[bus]
driver = "redis"
dsn = "redis://push:` + redisPassword + `@127.0.0.1:1/0"
[presence]
driver = "sql"
dsn = "postgres://push:` + pgPassword + `@127.0.0.1:1/push?sslmode=disable"
[[listener]]
address = "127.0.0.1:0"
routes = ["sub", "pub", "rest", "stat"]
[log]
level = "debug"
format = "json"
[observability]
address = "127.0.0.1:0"
`
	cfg, _, err := config.Parse([]byte(src), func(string) (string, bool) { return "", false })
	require.NoErrorf(t, err, "конфигурация случая обязана быть валидной")

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)
	base := "http://" + listenerAddress(t, out)

	sign := func(k, data string) string {
		mac := hmac.New(sha1.New, []byte(k))
		mac.Write([]byte(data))
		return hex.EncodeToString(mac.Sum(nil))
	}
	const priv, pub = "aa000000000000000000000000000001", "bb000000000000000000000000000002"
	pair := priv + ":" + pub + "." + sign(key, priv+":"+pub)
	diagnostic := priv + ":" + pub + "." + sign(testKey, priv+":"+pub)

	client := testClient(t)
	for _, rq := range []struct{ method, target, body string }{
		{http.MethodGet, "/bitrix/sub/?CHANNEL_ID=garbage", ""},
		{http.MethodGet, "/bitrix/sub/?CHANNEL_ID=" + priv + "." + sign(key+"x", priv), ""},
		{http.MethodGet, "/bitrix/sub/?CHANNEL_ID=" + url.QueryEscape(pair) + "&token=v5", ""},
		{http.MethodPost, "/bitrix/pub/?CHANNEL_ID=" + priv, `{"n":1}`},
		{http.MethodPost, "/bitrix/pub/?CHANNEL_ID=garbage", `{"n":1}`},
		{http.MethodPost, "/bitrix/rest/?CHANNEL_ID=" + url.QueryEscape(pair), "\xff\xff"},
		{http.MethodPost, "/bitrix/rest/?CHANNEL_ID=" + url.QueryEscape(diagnostic), strings.Repeat("x", 1<<20+1)},
		{http.MethodPost, "/bitrix/rest/?CHANNEL_ID=" + url.QueryEscape(pair), strings.Repeat("x", 1<<20+1)},
		{http.MethodGet, "/bitrix/pub/?CHANNEL_ID=" + priv, ""},
		{http.MethodGet, "/server-stat/", ""},
	} {
		req, err := http.NewRequestWithContext(t.Context(), rq.method, base+rq.target, strings.NewReader(rq.body))
		require.NoErrorf(t, err, "запрос %s %s собирается", rq.method, rq.target)
		resp, err := client.Do(req)
		require.NoErrorf(t, err, "запрос %s %s обслуживается", rq.method, rq.target)
		require.NoErrorf(t, resp.Body.Close(), "тело ответа закрывается")
	}

	cancel()
	require.NoErrorf(t, waitDone(t, done), "плановая остановка обязана завершаться без ошибки")

	log := out.String()
	require.Containsf(t, log, `"level":"DEBUG"`, "журнал случая обязан быть на уровне debug")
	for name, secret := range map[string]string{
		"ключ подписи": key, "диагностический ключ": testKey,
		"пароль Redis": redisPassword, "пароль PostgreSQL": pgPassword,
	} {
		assert.NotContainsf(t, log, secret, "%s не должен попадать в журнал ни на каком уровне (NFR-22)", name)
	}
}
