//go:build harness

package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// revision — REVISION клиента (client/src/consts.js:1), последний параметр URL.
const revision = "19"

// expiresMagic — Expires ответа 304, при котором pull.js читает Last-Message-Id
// (transport/longpolling.js:176).
const expiresMagic = "Thu, 01 Jan 1973 11:11:01 GMT"

// incoming — событие после кодека: mid и тело (text).
type incoming struct {
	mid  string
	text string
}

// decode — LegacyCodec или ProtobufCodec клиента: события ответа или кадра.
func decode(raw []byte, binary bool) ([]incoming, error) {
	var out []incoming
	if !binary {
		frames, err := protocol.DecodeLegacy(string(raw))
		if err != nil {
			return nil, err
		}
		for _, f := range frames {
			out = append(out, incoming{mid: f.MID.String(), text: f.Text})
		}
		return out, nil
	}
	var batch pb.ResponseBatch
	if err := proto.Unmarshal(raw, &batch); err != nil {
		return nil, err
	}
	for _, r := range batch.GetResponses() {
		for _, m := range r.GetOutgoingMessages().GetMessages() {
			id, err := protocol.MessageIDFromBytes(m.GetId())
			if err != nil {
				return nil, err
			}
			out = append(out, incoming{mid: id.String(), text: m.GetBody()})
		}
	}
	return out, nil
}

// client — Connector pull.js с одним транспортом: session.mid, повторы по
// последним десяти mid, задержки переподключения.
type client struct {
	name    string
	ws      bool
	binary  bool
	base    string // http(s)://хост[:порт] — путь добавляется по транспорту
	channel string // CHANNEL_ID: приватный и общий, каждый с подписью, через «/»
	log     *clientLog

	http      *http.Client
	attempt   int     // connectionAttempt
	mid       string  // session.mid
	restart   bool    // SERVER_RESTART: reconnect(…, 15)
	reloadWin *window // окно перечитывания: обрыв в нём — дефект; nil — окна нет
	stopped   chan struct{}
}

// path — getConnectionPathByType (connector.js:409-463): CHANNEL_ID, binaryMode,
// mid, revision — в этом порядке, encodeURIComponent каждого значения.
func (c *client) path() string {
	base := c.base + "/bitrix/sub/"
	if c.ws {
		base = "ws" + strings.TrimPrefix(c.base, "http") + "/bitrix/subws/"
	}
	q := "CHANNEL_ID=" + url.QueryEscape(c.channel)
	if c.binary {
		q += "&binaryMode=true"
	}
	if c.mid != "" {
		q += "&mid=" + c.mid
	}
	return base + "?" + q + "&revision=" + revision
}

// delay — getConnectionAttemptDelay (connector.js:508-529) с джиттером 20 %.
func delay(attempt int) time.Duration {
	s := 60.0
	switch {
	case attempt < 1:
		s = 0.5
	case attempt < 3:
		s = 5
	case attempt < 5:
		s = 25
	case attempt < 10:
		s = 45
	}
	s += s * rand.Float64() * 0.2 //nolint:gosec // G404: джиттер переподключения, не секрет
	return time.Duration(s * float64(time.Second))
}

// handle — handleIncomingEvents (connector.js:762-796): курсор — mid каждого
// события, команды модуля pull — внутренние. Повторы pull.js отбрасывает по
// последним десяти mid (checkDuplicate); здесь учёт ведётся до этого
// отбрасывания: повтор — дефект сервера, даже если клиент его скрыл бы.
func (c *client) handle(events []incoming) {
	if len(events) == 0 {
		c.mid = ""
		return
	}
	for _, e := range events {
		c.mid = e.mid
		var body struct {
			ModuleID string            `json:"module_id"`
			Command  string            `json:"command"`
			Params   map[string]string `json:"params"`
		}
		_ = json.Unmarshal([]byte(e.text), &body)
		if body.ModuleID == "pull" && strings.EqualFold(body.Command, "SERVER_RESTART") {
			c.log.serverRestart()
			c.restart = true
			continue
		}
		c.log.delivered(e.mid, body.Params["id"])
		if c.reloadWin != nil && c.reloadWin.active() {
			c.log.reloadDelivered()
		}
	}
}

// run — жизнь клиента до stop: connect, а после обрыва — scheduleReconnect.
func (c *client) run(stop <-chan struct{}) {
	defer close(c.stopped)
	for {
		c.attempt++
		var opened bool
		var err error
		if c.ws {
			opened, err = c.websocket(stop)
		} else {
			opened, err = c.poll(stop)
		}
		if opened {
			c.attempt = 0
		}
		if errors.Is(err, errFatal) {
			c.log.fatal(err)
			return
		}
		// Соединение кончилось не по остановке клиента: в окне перечитывания
		// это обрыв — перечитывание соединений не трогает (ADR-0070).
		select {
		case <-stop:
		default:
			if c.reloadWin != nil && c.reloadWin.active() {
				c.log.dropped()
			}
		}
		wait := delay(c.attempt)
		if c.restart {
			c.restart = false
			wait = 15 * time.Second
		}
		select {
		case <-stop:
			return
		case <-time.After(wait):
		}
	}
}

var errFatal = errors.New("клиент остановлен")

// poll — LongPollingConnector: запрос за запросом, пока ответ 200 или 304.
func (c *client) poll(stop <-chan struct{}) (bool, error) {
	opened := false
	for !c.restart {
		select {
		case <-stop:
			return opened, nil
		default:
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, c.path(), nil)
		if err != nil {
			return opened, err
		}
		res, err := c.http.Do(req)
		if err != nil {
			return opened, err
		}
		raw, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil {
			return opened, err
		}
		switch res.StatusCode {
		case http.StatusOK:
			opened = true
			events, err := decode(raw, c.binary)
			if err != nil {
				return opened, fmt.Errorf("%w: ответ не разобран: %v", errFatal, err)
			}
			c.handle(events)
		case http.StatusNotModified:
			opened = true
			if res.Header.Get("Expires") == expiresMagic && res.Header.Get("Last-Message-Id") != "" {
				c.mid = res.Header.Get("Last-Message-Id")
			}
		case http.StatusBadRequest:
			if strings.HasPrefix(string(raw), "4010") {
				return opened, fmt.Errorf("%w: %s", errFatal, raw)
			}
			return opened, fmt.Errorf("статус %d: %.80s", res.StatusCode, raw)
		default:
			c.log.status(res.StatusCode)
			return opened, fmt.Errorf("статус %d", res.StatusCode)
		}
	}
	return opened, nil
}

// websocket — WebSocketConnector: одно соединение до закрытия; SERVER_RESTART
// закрывает его со стороны клиента (reconnect → disconnect).
func (c *client) websocket(stop <-chan struct{}) (bool, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, res, err := websocket.Dial(ctx, c.path(), &websocket.DialOptions{HTTPClient: c.http})
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
	if err != nil {
		if res != nil {
			c.log.status(res.StatusCode)
		}
		return false, err
	}
	conn.SetReadLimit(1 << 24)
	go func() {
		select {
		case <-stop:
			_ = conn.Close(websocket.StatusNormalClosure, "")
		case <-ctx.Done():
		}
	}()
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			code := websocket.CloseStatus(err)
			c.log.closed(int(code))
			if code == 4010 {
				return true, fmt.Errorf("%w: закрыто 4010", errFatal)
			}
			return true, err
		}
		events, err := decode(raw, c.binary)
		if err != nil {
			return true, fmt.Errorf("%w: кадр не разобран: %v", errFatal, err)
		}
		c.handle(events)
		if c.restart {
			_ = conn.Close(3002, "server was restarted") // CloseReasons.SERVER_RESTARTED (consts.js:33)
			return true, nil
		}
	}
}

// httpClient — XMLHttpRequest браузера: таймаут запроса 60 с
// (LONG_POLLING_TIMEOUT), самоподписанный сертификат 8894 принимается.
func httpClient() *http.Client {
	tr := &http.Transport{
		// Стенд: сертификат nginx самоподписан.
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // G402: см. строку выше
		MaxIdleConnsPerHost: 1,
	}
	return &http.Client{Timeout: 60 * time.Second, Transport: tr}
}
