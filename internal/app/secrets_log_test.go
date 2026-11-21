package app

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04)
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol/pb"
)

// Секреты не попадают в журнал ни на одном уровне (NFR-22), в том числе на
// debug, где пишется больше всего: отказы запросов с причинами, повторы
// подключения драйверов, сообщения go-redis. Процесс идёт с ключом и
// диагностическим ключом подписи, с секретом публикации (ADR-0075) и с
// паролями в строках подключения шины и присутствия к недоступным сервисам:
// так драйверы пишут об отказах подключения. Он обслуживает запросы на всех
// маршрутах, включая отказы и публикации с паролем Basic, верным и неверным.
// Ни одна запись не несёт ни ключа, ни пароля ни в каком виде. Секретом
// считается и идентификатор канала, который недоверенный клиент назвал
// получателем: знание приватного id равно праву читать канал, а отказы 4020 и
// 4021 пишутся в журнал.
func TestSecretsStayOutOfDebugLog(t *testing.T) {
	const (
		key           = "signing-key-NFR22-main"
		testKey       = "signing-key-NFR22-diagnostic-ADR-0060"
		redisPassword = "RedisNFR22Secret"
		pgPassword    = "PgNFR22Secret"
		publishSecret = "publish-secret-NFR22-0123456789abcdef"
		wrongPassword = "wrong-publish-secret-NFR22-0123456789"
	)
	src := `
[server]
mode = "single"
# Шина недоступна, и отправитель повторяет публикации до срока остановки
# (ADR-0080): срок короткий, чтобы остановка уложилась в ожидание теста.
shutdown_delay = "0s"
shutdown_timeout = "1s"
[[tenant]]
id = "default"
key = "` + key + `"
publish_auth = "basic"
publish_secret = "` + publishSecret + `"
[security]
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
routes = ["sub", "pub", "rest"]
[log]
level = "debug"
format = "json"
[observability]
address = "127.0.0.1:0"
`
	cfg, _, err := config.Parse([]byte(src), func(string) (string, bool) { return "", false })
	require.NoErrorf(t, err, "конфигурация случая обязана быть валидной")
	basic := func(password string) string {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte("default:"+password))
	}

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

	// Получатели недоверенной публикации, отвергнутые моделью доверия:
	// приватный канал (4020) и канал, названный публичным, с чужой подписью
	// (4021). Их идентификаторов нет больше нигде в запросах случая.
	const refusedPrivate, refusedPublic = "dd0000000000000000000000000000d4", "ee0000000000000000000000000000e5"
	untrusted := func(receiver *pb.Receiver) string {
		raw, err := proto.Marshal(&pb.RequestBatch{Requests: []*pb.Request{{
			Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{
				Messages: []*pb.IncomingMessage{{Receivers: []*pb.Receiver{receiver}, Body: `{"n":1}`}},
			}},
		}}})
		require.NoErrorf(t, err, "батч недоверенной публикации обязан кодироваться")
		return string(raw)
	}
	idOf := func(hexID string) []byte {
		id, err := hex.DecodeString(hexID)
		require.NoErrorf(t, err, "идентификатор канала %s — hex", hexID)
		return id
	}

	client := testClient(t)
	for _, rq := range []struct{ method, target, body, auth string }{
		{http.MethodGet, "/bitrix/sub/?CHANNEL_ID=garbage", "", ""},
		{http.MethodGet, "/bitrix/sub/?CHANNEL_ID=" + priv + "." + sign(key+"x", priv), "", ""},
		{http.MethodGet, "/bitrix/sub/?CHANNEL_ID=" + url.QueryEscape(pair) + "&token=v5", "", ""},
		{http.MethodPost, "/bitrix/pub/?CHANNEL_ID=" + priv, `{"n":1}`, ""},
		{http.MethodPost, "/bitrix/pub/?CHANNEL_ID=garbage", `{"n":1}`, ""},
		{http.MethodPost, "/bitrix/rest/?CHANNEL_ID=" + url.QueryEscape(pair), "\xff\xff", ""},
		{http.MethodPost, "/bitrix/rest/?CHANNEL_ID=" + url.QueryEscape(pair), untrusted(&pb.Receiver{Id: idOf(refusedPrivate), IsPrivate: true}), ""},
		{http.MethodPost, "/bitrix/rest/?CHANNEL_ID=" + url.QueryEscape(pair), untrusted(&pb.Receiver{Id: idOf(refusedPublic), Signature: idOf(refusedPrivate)}), ""},
		{http.MethodPost, "/bitrix/rest/?CHANNEL_ID=" + url.QueryEscape(diagnostic), strings.Repeat("x", 1<<20+1), ""},
		{http.MethodPost, "/bitrix/rest/?CHANNEL_ID=" + url.QueryEscape(pair), strings.Repeat("x", 1<<20+1), ""},
		{http.MethodGet, "/bitrix/pub/?CHANNEL_ID=" + priv, "", ""},
		{http.MethodPost, "/bitrix/pub/?CHANNEL_ID=" + priv, `{"n":2}`, basic(publishSecret)},
		{http.MethodPost, "/bitrix/pub/?CHANNEL_ID=garbage", `{"n":2}`, basic(wrongPassword)},
		{http.MethodGet, "/bitrix/pub/?CHANNEL_ID=" + priv, "", basic(wrongPassword)},
	} {
		req, err := http.NewRequestWithContext(t.Context(), rq.method, base+rq.target, strings.NewReader(rq.body))
		require.NoErrorf(t, err, "запрос %s %s собирается", rq.method, rq.target)
		if rq.auth != "" {
			req.Header.Set("Authorization", rq.auth)
		}
		resp, err := client.Do(req)
		require.NoErrorf(t, err, "запрос %s %s обслуживается", rq.method, rq.target)
		require.NoErrorf(t, resp.Body.Close(), "тело ответа закрывается")
	}

	cancel()
	require.NoErrorf(t, waitDone(t, done), "плановая остановка обязана завершаться без ошибки")

	log := out.String()
	require.Containsf(t, log, `"level":"DEBUG"`, "журнал случая обязан быть на уровне debug")
	require.Containsf(t, log, `"code":4020`, "отказ 4020 обязан дойти до журнала, иначе случай ничего не проверяет")
	require.Containsf(t, log, `"code":4021`, "отказ 4021 обязан дойти до журнала, иначе случай ничего не проверяет")
	require.Containsf(t, log, `"reason":"wrong_password"`,
		"отказ 4026 неверному паролю обязан дойти до журнала, иначе случай ничего не проверяет")
	goodBasic := strings.TrimPrefix(basic(publishSecret), "Basic ")
	wrongBasic := strings.TrimPrefix(basic(wrongPassword), "Basic ")
	for name, secret := range map[string]string{
		"ключ подписи": key, "диагностический ключ": testKey,
		"пароль Redis": redisPassword, "пароль PostgreSQL": pgPassword,
		"секрет публикации": publishSecret, "неверный пароль публикации": wrongPassword,
		"заголовок Basic с секретом": goodBasic, "заголовок Basic с неверным паролем": wrongBasic,
		"приватный канал отказа 4020": refusedPrivate, "канал отказа 4021": refusedPublic,
	} {
		assert.NotContainsf(t, log, secret, "%s не должен попадать в журнал ни на каком уровне (NFR-22)", name)
	}
}
