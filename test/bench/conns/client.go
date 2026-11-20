//go:build harness

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04)
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// marker — начало легаси-кадра сообщения: по нему считаются доставки в
// потоке, не разбирая JSON.
var marker = []byte("#!NGINXNMS!#")

func signed(key, ch string) string {
	mac := hmac.New(sha1.New, []byte(key))
	mac.Write([]byte(ch))
	return ch + "." + hex.EncodeToString(mac.Sum(nil))
}

// dial — TCP к слушателю sub. Закрытие — сбросом (SO_LINGER 0): иначе
// закрытые клиентом соединения минуту стоят в TIME_WAIT, и ряд замеров в одном
// сетевом пространстве исчерпывает эфемерные порты.
func dial(d *net.Dialer, host string) (net.Conn, error) {
	c, err := d.Dial("tcp", host)
	if err != nil {
		return nil, err
	}
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	return c, nil
}

// dialer — настройка соединения; rcvbuf > 0 — приёмный буфер сокета, заданный
// до соединения, чтобы окно TCP было маленьким с первого пакета (медленный
// клиент).
func dialer(rcvbuf int) *net.Dialer {
	d := &net.Dialer{Timeout: 30 * time.Second}
	if rcvbuf > 0 {
		d.Control = func(_, _ string, c syscall.RawConn) error {
			var serr error
			err := c.Control(func(fd uintptr) {
				serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, rcvbuf)
			})
			if err != nil {
				return err
			}
			return serr
		}
	}
	return d
}

// openWS — апгрейд вручную: клиент библиотеки держал бы на соединение свой
// http.Transport и пару буферов, и цена клиента мешала бы замеру процесса.
func openWS(d *net.Dialer, base, channelID, cursor string) (net.Conn, *bufio.Reader, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, nil, err
	}
	c, err := dial(d, u.Host)
	if err != nil {
		return nil, nil, err
	}
	target := "/bitrix/subws/?CHANNEL_ID=" + url.QueryEscape(channelID)
	if cursor != "" {
		target += "&mid=" + cursor
	}
	req := "GET " + target + " HTTP/1.1\r\nHost: " + u.Host + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: AQIDBAUGBwgJCgsMDQ4PEC==\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, werr := io.WriteString(c, req); werr != nil {
		_ = c.Close()
		return nil, nil, werr
	}
	r := bufio.NewReaderSize(c, 4096)
	// Ответ 101 без тела: соединение c уходит вызывающему, закрывать нечего.
	res, err := http.ReadResponse(r, nil) //nolint:bodyclose // см. строку выше
	if err != nil {
		_ = c.Close()
		return nil, nil, err
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		_ = c.Close()
		return nil, nil, fmt.Errorf("апгрейд: %s", res.Status)
	}
	return c, r, nil
}

// readFrame читает кадр процесса (без маски) и возвращает его тело; кадры
// управления (ping) возвращаются с opcode. Клиент сценария на них не отвечает:
// период ping процесса (transport.defaultPingInterval) дольше сценария.
func readFrame(r *bufio.Reader) (byte, []byte, error) {
	var head [2]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	n := uint64(head[1] & 0x7f)
	switch n {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		n = binary.BigEndian.Uint64(ext[:])
	}
	if n > 1<<26 {
		return 0, nil, errors.New("кадр больше 64 МиБ")
	}
	body := make([]byte, n)
	_, err := io.ReadFull(r, body)
	return head[0] & 0x0f, body, err
}

// count — сколько сообщений в текстовом кадре.
func count(body []byte) int { return bytes.Count(body, marker) }

// openLP — запрос long-polling, отправленный и оставленный ждать ответа.
func openLP(d *net.Dialer, base, channelID string) (net.Conn, *bufio.Reader, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, nil, err
	}
	c, err := dial(d, u.Host)
	if err != nil {
		return nil, nil, err
	}
	return c, bufio.NewReaderSize(c, 4096), pollOn(c, u.Host, channelID)
}

func pollOn(c net.Conn, host, channelID string) error {
	req := "GET /bitrix/sub/?CHANNEL_ID=" + url.QueryEscape(channelID) + " HTTP/1.1\r\nHost: " + host + "\r\n\r\n"
	_, err := io.WriteString(c, req)
	return err
}

// publish — текстовая публикация на доверенный маршрут.
func publish(client *http.Client, pub, channel, body string, expiry int) error {
	req, err := http.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		pub+"/bitrix/pub/?CHANNEL_ID="+channel,
		strings.NewReader(body),
	)
	if err != nil {
		return err
	}
	req.Header.Set("Message-Expiry", strconv.Itoa(expiry))
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("публикация: %s", res.Status)
	}
	return nil
}
