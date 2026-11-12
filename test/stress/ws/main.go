//go:build harness

// Command ws — порядок живой доставки одному WebSocket-подписчику против
// порядка mid при нескольких параллельных издателях. Инверсия — доставка mid
// меньше уже доставленного; ненулевое число инверсий или недоставленные
// сообщения — код выхода 1.
//
// Харнесс аудита (перепроверка V1, находка П4-02, docs/plans/02-audit.md): на
// коде до шага 20 — три инверсии на тысячу сообщений при четырёх издателях.
// Собирается с тегом harness (make build/harness):
//
//	go run -tags harness ./test/stress/ws -base 127.0.0.1:8080
package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04)
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"bsetup-push/internal/protocol"
)

func main() {
	base := flag.String("base", "127.0.0.1:8080", "хост:порт слушателя с маршрутами sub и pub")
	key := flag.String("key", "dev-only-insecure-key-do-not-deploy", "ключ подписи (security.key)")
	pubs := flag.Int("pubs", 4, "параллельных издателей")
	per := flag.Int("per", 250, "сообщений на издателя")
	flag.Parse()

	ch := fmt.Sprintf("%032x", rand.Uint64()) //nolint:gosec // G404: случайный канал прогона, не секрет
	mac := hmac.New(sha1.New, []byte(*key))
	mac.Write([]byte(ch))
	channelID := ch + "." + hex.EncodeToString(mac.Sum(nil))

	ctx := context.Background()
	conn, resp, err := websocket.Dial(ctx, "ws://"+*base+"/bitrix/subws/?CHANNEL_ID="+channelID, nil)
	if err != nil {
		log.Fatalf("подключение WebSocket: %v", err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	conn.SetReadLimit(1 << 24)

	want := *pubs * *per
	var mids []string
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for len(mids) < want {
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, data, err := conn.Read(rctx)
			cancel()
			if err != nil {
				log.Printf("чтение остановлено: %v", err)
				return
			}
			frames, err := protocol.DecodeLegacy(string(data))
			if err != nil {
				log.Fatalf("кадр не разбирается: %v", err)
			}
			for _, f := range frames {
				mids = append(mids, f.MID.String())
			}
		}
	}()
	time.Sleep(200 * time.Millisecond) // подписчику — время встать в реестр

	var wg sync.WaitGroup
	for p := range *pubs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cl := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}}
			for i := range *per {
				req, err := http.NewRequestWithContext(
					context.Background(),
					http.MethodPost,
					"http://"+*base+"/bitrix/pub/?CHANNEL_ID="+ch,
					strings.NewReader(fmt.Sprintf(`"p%d-%d"`, p, i)),
				)
				if err != nil {
					log.Fatalf("запрос публикации: %v", err)
				}
				req.Header.Set("Message-Expiry", "3600")
				res, err := cl.Do(req)
				if err != nil {
					log.Fatalf("публикация: %v", err)
				}
				_, _ = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close()
			}
		}()
	}
	wg.Wait()
	<-readDone
	_ = conn.Close(websocket.StatusNormalClosure, "")

	inversions := 0
	for i := 1; i < len(mids); i++ {
		if mids[i] < mids[i-1] {
			inversions++
		}
	}
	fmt.Printf("получено %d из %d, инверсий порядка mid в живой доставке: %d\n", len(mids), want, inversions)
	if inversions > 0 || len(mids) < want {
		os.Exit(1)
	}
}
