package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Облачный портал с префиксом на прямом TLS-слушателе (FR-61, FR-65, FR-51;
// сценарий 3 ADR-0076): shared_server_address = <хост>/portal-a, и портал
// строит https://<адрес>/portal-a/pub/, wss://…/portal-a/subws/,
// https://…/portal-a/rest/. Векторы посчитаны вне Go — openssl считает тот же
// hash_hmac, что модуль pull; команда — у каждой константы.
const (
	cloudKeyA    = "cloud-key-of-portal-a.0123456789abcdef"
	cloudClientA = "6f1ed002ab5595859014ebf0951522d9"
	cloudPrivate = "aa000000000000000000000000000001"
	cloudPublic  = "bb000000000000000000000000000002"

	// printf %s aa000000000000000000000000000001:bb000000000000000000000000000002 | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
	cloudSigPair = "fe3e21e6de3760fb37c89ab9ab649573b909c281"
	// printf %s public:bb000000000000000000000000000002 | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
	cloudSigPublic = "74d81daf04319f83e2bfca7b6cdf16eefa70f5f5"
	// cloudBody — тело «Проверки системы», md5 случайного числа:
	//   printf %s 5d41402abc4b2a76b9719d911017c592 | openssl dgst -sha1 -hmac cloud-key-of-portal-a.0123456789abcdef
	cloudBody    = "5d41402abc4b2a76b9719d911017c592"
	cloudSigBody = "02cbaa4a57516e429d983b9a303170fa42dfb1dd"
)

// cloudTLSConfig — облачный процесс с одним TLS-слушателем на все маршруты:
// портал публикует на тот же внешний адрес, что слушают браузеры. Пауза
// shutdown_delay нулевая: тест проверяет облачный портал, а не
// SERVER_RESTART, и остановка, заставшая подписку в реестре, иначе ждала бы
// умолчание 5 с — ровно столько, сколько waitDone отводит на всю остановку.
func cloudTLSConfig(t *testing.T, certFile, keyFile string) config.Config {
	t.Helper()
	src := fmt.Sprintf(`
[server]
mode = "standalone"
cloud_mode = true
shutdown_delay = "0s"
shutdown_timeout = "5s"
[store]
driver = "memory"
[[listener]]
address = "127.0.0.1:0"
routes = ["sub", "pub", "rest"]
[listener.tls]
cert_file = %q
key_file = %q
[log]
level = "info"
format = "json"
[observability]
address = "127.0.0.1:0"
[[tenant]]
id = "portal-a"
key = %q
client_id = %q
`, certFile, keyFile, cloudKeyA, cloudClientA)
	cfg, _, err := config.Parse([]byte(src), func(string) (string, bool) { return "", false })
	require.NoErrorf(t, err, "облачная конфигурация с TLS-слушателем обязана приниматься: %v", err)
	return cfg
}

// tlsClient — клиент, проверяющий цепочку по-настоящему; без keep-alive, как
// testClient: остановке не должно достаться соединение, открытое впрок.
func tlsClient(t *testing.T, pool *x509.CertPool) *http.Client {
	t.Helper()
	transport := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

// Подписка wss://…/portal-a/subws/?…&clientId=… получает и подписанную
// публикацию PHP /portal-a/pub/?clientId=…&signature=…, и браузерную
// публикацию /portal-a/rest/ без clientId; неподписанная публикация — 4026.
func TestCloudPortalWithPrefixOverTLS(t *testing.T) {
	certFile, keyFile, pool := selfSignedCert(t)
	out := &syncBuffer{}
	done, cancel := startRun(cloudTLSConfig(t, certFile, keyFile), nil, out)
	defer cancel()
	waitStarted(t, out)
	address, _ := logRecord(t, out.String(), "слушатель поднят")["address"].(string)
	require.NotEmptyf(t, address, "запись о слушателе обязана нести фактический адрес")
	base := "https://" + address + "/portal-a"
	client := tlsClient(t, pool)
	pair := cloudPrivate + ":" + cloudPublic + "." + cloudSigPair

	conn, resp, err := websocket.Dial(t.Context(),
		"wss://"+address+"/portal-a/subws/?CHANNEL_ID="+pair+"&clientId="+cloudClientA+"&revision=19",
		&websocket.DialOptions{HTTPClient: client})
	require.NoErrorf(t, err, "подписка по префиксу поверх TLS обязана подключаться")
	require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд — 101")
	t.Cleanup(func() { _ = conn.CloseNow() })
	metrics := observabilityAddress(t, out)
	require.Eventuallyf(t, func() bool {
		return strings.Contains(metricsText(metrics), `bsetup_push_connections{transport="websocket"} 1`)
	}, 3*time.Second, 5*time.Millisecond, "подписка обязана встать в реестр")

	code, text := send(t, client, base+"/pub/?clientId="+cloudClientA+"&CHANNEL_ID="+cloudPrivate+
		"&signature="+cloudSigBody, cloudBody)
	require.Equalf(t, http.StatusOK, code, "подписанная публикация принимается, тело: %q", text)
	assert.Equalf(t, cloudBody, readText(t, conn), "подписчик получает публикацию PHP")

	sig, err := hex.DecodeString(cloudSigPublic)
	require.NoErrorf(t, err, "подпись теста — hex")
	frame, err := protocol.EncodeFrame(&pb.RequestBatch{Requests: []*pb.Request{{
		Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{
			Messages: []*pb.IncomingMessage{{
				Receivers: []*pb.Receiver{{Id: mustHex(t, cloudPublic), Signature: sig}},
				Body:      `{"n":2}`,
			}},
		}},
	}}})
	require.NoErrorf(t, err, "кадр /rest/ кодируется")
	code, text = send(t, client, base+"/rest/?CHANNEL_ID="+pair, string(frame))
	require.Equalf(t, http.StatusOK, code, "браузерная публикация /rest/ без clientId обслуживается, тело: %q", text)
	assert.Equalf(t, `{"n":2}`, readText(t, conn), "подписчик получает браузерную публикацию")

	code, text = send(t, client, base+"/pub/?clientId="+cloudClientA+"&CHANNEL_ID="+cloudPrivate, cloudBody)
	assert.Equalf(t, http.StatusBadRequest, code, "неподписанная публикация отвергается")
	assert.Equalf(t, "4026: Wrong request signature.", text, "отказ — 4026")

	// Подписка закрывается до остановки, и остановка начинается, когда реестр
	// её отпустил: тест проверяет облачный портал, а не SERVER_RESTART.
	require.NoError(t, conn.CloseNow())
	require.Eventuallyf(t, func() bool {
		return strings.Contains(metricsText(metrics), `bsetup_push_connections{transport="websocket"} 0`)
	}, 3*time.Second, 5*time.Millisecond, "закрытая подписка обязана уйти из реестра")
	cancel()
	require.NoError(t, waitDone(t, done))
}

// send — POST с телом; статус и тело ответа.
func send(t *testing.T, client *http.Client, url, payload string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(payload))
	require.NoErrorf(t, err, "запрос %s собирается", url)
	resp, err := client.Do(req)
	require.NoErrorf(t, err, "слушатель принимает запрос %s", url)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoErrorf(t, err, "тело ответа читается")
	return resp.StatusCode, string(raw)
}

// readText — тело единственного события очередного текстового кадра.
func readText(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, data, err := conn.Read(ctx)
	require.NoErrorf(t, err, "кадр обязан прийти")
	frames, err := protocol.DecodeLegacy(string(data))
	require.NoErrorf(t, err, "кадр — легаси-поток: %q", data)
	require.Lenf(t, frames, 1, "одно событие в кадре: %q", data)
	return frames[0].Text
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(s)
	require.NoErrorf(t, err, "%q — hex", s)
	return raw
}
