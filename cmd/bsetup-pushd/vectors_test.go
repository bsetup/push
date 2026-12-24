package main

import (
	"bufio"
	"crypto/hmac"
	"crypto/md5"  //nolint:gosec // G501: рецепт тестового клиента стенда — publicId = md5(privateId), не криптография
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04)
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const vectorKey = "ключ стенда smoke.py"

const vectorConfig = `
[server]
mode = "standalone"
[[tenant]]
id = "default"
key = "` + vectorKey + `"
[store]
driver = "memory"
[[listener]]
address = "127.0.0.1:0"
routes = ["sub"]
[[listener]]
address = "127.0.0.1:0"
routes = ["pub", "rest"]
[log]
level = "info"
format = "json"
[observability]
address = "127.0.0.1:0"
`

// Флаги сборки совпадают с go test ради повторного использования кеша.
func buildBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bsetup-pushd")
	args := []string{"build", "-o", bin}
	if raceBuild {
		args = append(args, "-race")
	}
	cmd := exec.Command("go", append(args, ".")...)
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "бинарь обязан собираться: %s", out)
	return bin
}

func startBinary(t *testing.T, bin string) map[string]string {
	t.Helper()
	cmd := exec.Command(bin, "serve", "-config", writeConfig(t, vectorConfig))
	out := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	require.NoErrorf(t, cmd.Start(), "serve обязан запускаться")
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	addrs := map[string]string{}
	ok := assert.Eventually(t, func() bool {
		for _, line := range strings.Split(out.String(), "\n") {
			var rec struct {
				Msg     string   `json:"msg"`
				Address string   `json:"address"`
				Routes  []string `json:"routes"`
			}
			if json.Unmarshal([]byte(line), &rec) == nil && rec.Msg == "слушатель поднят" && len(rec.Routes) > 0 {
				addrs[rec.Routes[0]] = rec.Address
			}
		}
		return strings.Contains(out.String(), "процесс запущен") && len(addrs) == 2
	}, 30*time.Second, 20*time.Millisecond)
	if !ok {
		t.Fatalf("serve не сообщил о слушателях, вывод: %s", out.String())
	}
	return addrs
}

func smokeChannel(seed string) string {
	privSum := md5.Sum([]byte(seed)) //nolint:gosec // G401: рецепт стенда
	priv := hex.EncodeToString(privSum[:])
	pubSum := md5.Sum([]byte(priv)) //nolint:gosec // G401: рецепт стенда
	pub := hex.EncodeToString(pubSum[:])
	mac := hmac.New(sha1.New, []byte(vectorKey))
	mac.Write([]byte(priv + ":" + pub))
	return priv + ":" + pub + "." + hex.EncodeToString(mac.Sum(nil))
}

// Векторы smoke.py стенда оригинала №8 и №11 проверяются на бинаре.
func TestSmokeVectorsAgainstBinary(t *testing.T) {
	addrs := startBinary(t, buildBinary(t))
	chanID := smokeChannel("felix-1")

	// Клиент сначала пишет всё тело: ранний ответ оборвал бы запись.
	t.Run("8 тело сверх max_payload — 413", func(t *testing.T) {
		conn, err := net.Dial("tcp", addrs["pub"])
		require.NoErrorf(t, err, "подключение к слушателю pub")
		defer func() { _ = conn.Close() }()
		require.NoErrorf(t, conn.SetDeadline(time.Now().Add(20*time.Second)), "срок соединения ставится")

		body := strings.Repeat("x", 1024*1024+10)
		_, err = io.WriteString(conn, fmt.Sprintf("POST /bitrix/rest/?CHANNEL_ID=%s HTTP/1.1\r\n"+
			"Host: push-pub\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", chanID, len(body), body))
		require.NoErrorf(t, err, "тело уходит целиком: сервер не рвёт запись до 413")

		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoErrorf(t, err, "ответ читается после записи тела")
		defer func() { _ = resp.Body.Close() }()
		assert.Equalf(t, http.StatusRequestEntityTooLarge, resp.StatusCode, "HTTP 413")
	})

	t.Run("11 апгрейд — путь сравнивается точно", func(t *testing.T) {
		for _, tt := range []struct {
			path    string
			upgrade bool
		}{
			{"/bitrix/subws/?CHANNEL_ID=" + chanID, true},
			{"/bitrix/subws/x?CHANNEL_ID=" + chanID, false},
		} {
			conn, err := net.Dial("tcp", addrs["sub"])
			require.NoErrorf(t, err, "подключение к слушателю sub")
			require.NoErrorf(t, conn.SetDeadline(time.Now().Add(10*time.Second)), "срок соединения ставится")
			_, err = io.WriteString(conn, "GET "+tt.path+" HTTP/1.1\r\nHost: push-sub\r\nUpgrade: websocket\r\n"+
				"Connection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
			require.NoErrorf(t, err, "запрос апгрейда уходит")

			head, err := bufio.NewReader(conn).ReadString('\n')
			_ = conn.Close()
			require.NoErrorf(t, err, "первая строка ответа на %s приходит в десять секунд", tt.path)
			assert.Equalf(t, tt.upgrade, strings.Contains(head, "101"), "%s → %q", tt.path, head)
		}
	})
}
