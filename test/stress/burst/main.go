//go:build harness

// Command burst — всплеск одному подписчику: один запрос PHP-формы
// (RequestBatch из N сообщений одному каналу, binaryMode) против одного
// быстрого подписчика WebSocket на localhost, -rounds раз на свежем
// соединении. Печатает, сколько раундов кончились закрытием соединения
// сервером и с каким кодом, и сколько сообщений дошло; хоть одно закрытие или
// недошедшее сообщение — код выхода 1.
//
// Харнесс финальной проверки (Ф-В1, docs/plans/02-audit.md): партия
// конвейера рассылается подряд, и на кандидате rc.3 очередь соединения в
// шестьдесят четыре места закрывала исправный WebSocket кодом 1013 на запросе
// из ста сообщений в 12–15 раундах из 20, а эфемерные сообщения всплеска
// терялись насовсем. С -extra после закрытия в канал публикуется ещё столько
// сообщений, и клиент переподключается с курсором — mid последнего
// полученного, как session.mid у pull.js. Собирается с тегом harness
// (make build/harness):
//
//	go run -tags harness ./test/stress/burst -base http://127.0.0.1:8080 -n 100 -rounds 20 [-expiry 0]
package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04)
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

func main() {
	base := flag.String("base", "http://127.0.0.1:8080", "адрес слушателя с маршрутами sub и pub")
	key := flag.String("key", "dev-only-insecure-key-do-not-deploy", "ключ подписи (security.key)")
	n := flag.Int("n", 100, "сообщений в запросе (не больше max_messages_per_request)")
	rounds := flag.Int("rounds", 20, "раундов, каждый на свежем соединении и своём канале")
	expiry := flag.Uint("expiry", 3600, "expiry сообщений; 0 — эфемерные")
	extra := flag.Int(
		"extra",
		-1,
		"после закрытия: опубликовать ещё столько сообщений и переподключиться с курсором; -1 — нет",
	)
	flag.Parse()

	outcomes := map[string]int{}
	total := 0
	for r := range *rounds {
		ch := fmt.Sprintf("%032x", rand.Uint64()) //nolint:gosec // G404: случайный канал прогона, не секрет
		mac := hmac.New(sha1.New, []byte(*key))
		mac.Write([]byte(ch))
		target := "ws" + strings.TrimPrefix(*base, "http") + "/bitrix/subws/?CHANNEL_ID=" + ch + "." +
			hex.EncodeToString(mac.Sum(nil))

		conn := dial(target)
		got, last := 0, ""
		bodies := map[string]bool{}
		end := make(chan string, 1)
		go func() {
			end <- readAll(conn, func(f protocol.LegacyFrame) {
				got++
				bodies[f.Text] = true
				last = f.MID.String()
			})
		}()
		time.Sleep(100 * time.Millisecond)                  // подписке — время встать в реестр
		publish(*base, batchOf(ch, r, *n, uint32(*expiry))) //nolint:gosec // G115: expiry из флага
		outcome := <-end
		outcomes[outcome]++
		total += got
		_ = conn.CloseNow()

		if *extra >= 0 && strings.HasPrefix(outcome, "закрыто") {
			for i := range *extra {
				text(*base, ch, fmt.Sprintf(`{"r":%d,"x":%d}`, r, i), *expiry)
			}
			time.Sleep(50 * time.Millisecond)
			again := dial(target + "&mid=" + last)
			readAll(again, func(f protocol.LegacyFrame) { bodies[f.Text] = true })
			_ = again.CloseNow()
			fmt.Printf("раунд %d: %s; после переподключения с курсором получено %d из %d опубликованных\n",
				r, outcome, len(bodies), *n+*extra)
		}
	}
	fmt.Printf("раундов %d по %d сообщений (expiry %d): исходы %v; дошло %d из %d\n",
		*rounds, *n, *expiry, outcomes, total, *rounds**n)
	if outcomes["тишина"] != *rounds || total != *rounds**n {
		os.Exit(1)
	}
}

func dial(target string) *websocket.Conn {
	conn, res, err := websocket.Dial(context.Background(), target, nil)
	if err != nil {
		log.Fatalf("WebSocket: %v", err)
	}
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
	conn.SetReadLimit(1 << 24)
	return conn
}

// readAll читает кадры до полуторасекундной тишины или закрытия и говорит,
// чем кончилось: «тишина» — всё дошло и соединение живо.
func readAll(conn *websocket.Conn, each func(protocol.LegacyFrame)) string {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		_, data, err := conn.Read(ctx)
		cancel()
		if err != nil {
			var ce websocket.CloseError
			if errors.As(err, &ce) {
				return fmt.Sprintf("закрыто %d", ce.Code)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return "тишина"
			}
			return "обрыв"
		}
		frames, err := protocol.DecodeLegacy(string(data))
		if err != nil {
			log.Fatalf("кадр WebSocket: %v", err)
		}
		for _, f := range frames {
			each(f)
		}
	}
}

// batchOf — запрос PHP-формы: n сообщений одному приватному каналу.
func batchOf(ch string, r, n int, expiry uint32) []byte {
	id, _ := hex.DecodeString(ch)
	msgs := make([]*pb.IncomingMessage, 0, n)
	for i := range n {
		msgs = append(msgs, &pb.IncomingMessage{Receivers: []*pb.Receiver{{IsPrivate: true, Id: id}},
			Expiry: expiry, Body: fmt.Sprintf(`{"r":%d,"i":%d}`, r, i), Type: "x"})
	}
	raw, err := proto.Marshal(&pb.RequestBatch{Requests: []*pb.Request{{Command: &pb.Request_IncomingMessages{
		IncomingMessages: &pb.IncomingMessagesRequest{Messages: msgs}}}}})
	if err != nil {
		log.Fatalf("батч: %v", err)
	}
	return raw
}

func publish(base string, raw []byte) {
	rq, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		base+"/bitrix/pub/?binaryMode=true", bytes.NewReader(raw))
	if err != nil {
		log.Fatalf("запрос публикации: %v", err)
	}
	rq.Header.Set("Content-Type", "application/octet-stream")
	res, err := http.DefaultClient.Do(rq)
	if err != nil {
		log.Fatalf("публикация: %v", err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		log.Fatalf("публикация: статус %d", res.StatusCode)
	}
}

func text(base, ch, body string, expiry uint) {
	rq, err := http.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		base+"/bitrix/pub/?CHANNEL_ID="+ch,
		strings.NewReader(body),
	)
	if err != nil {
		log.Fatalf("публикация: %v", err)
	}
	rq.Header.Set("Message-Expiry", strconv.FormatUint(uint64(expiry), 10))
	res, err := http.DefaultClient.Do(rq)
	if err != nil {
		log.Fatalf("публикация: %v", err)
	}
	_ = res.Body.Close()
}
