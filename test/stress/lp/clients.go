//go:build harness

package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"bsetup-push/internal/protocol"
)

// answer — ответ одного опроса: статус, события и заголовок курсора.
type answer struct {
	status int
	mids   []string
	bodies []string
	header string
}

// poller — клиент long-polling по правилу pull.js: курсор — mid последнего
// события ответа, на 304 — непустой Last-Message-Id.
type poller struct {
	base      string
	channelID string
	client    *http.Client
	cursor    string
	d         delivered
}

func newPoller(base, channelID string) *poller {
	return &poller{base: base, channelID: channelID, client: &http.Client{Timeout: 60 * time.Second}}
}

func (p *poller) poll(cursor string) answer {
	u := p.base + "/bitrix/sub/?CHANNEL_ID=" + p.channelID
	if cursor != "" {
		u += "&mid=" + cursor
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, u, nil)
	if err != nil {
		log.Fatalf("запрос опроса: %v", err)
	}
	res, err := p.client.Do(req)
	if err != nil {
		log.Fatalf("опрос: %v", err)
	}
	raw, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil {
		log.Fatalf("тело опроса: %v", err)
	}
	out := answer{status: res.StatusCode, header: res.Header.Get("Last-Message-Id")}
	switch res.StatusCode {
	case http.StatusOK:
		frames, err := protocol.DecodeLegacy(string(raw))
		if err != nil {
			log.Fatalf("ответ опроса не разбирается: %v", err)
		}
		for _, f := range frames {
			out.mids = append(out.mids, f.MID.String())
			out.bodies = append(out.bodies, f.Text)
		}
	case http.StatusNotModified:
	default:
		log.Fatalf("опрос: статус %d: %s", res.StatusCode, raw)
	}
	return out
}

// take применяет ответ: события — в учёт, курсор — по правилу pull.js.
func (p *poller) take(a answer) {
	switch {
	case a.status == http.StatusOK && len(a.mids) > 0:
		for i := range a.mids {
			p.d.add(a.mids[i], a.bodies[i])
		}
		p.cursor = a.mids[len(a.mids)-1]
	case a.status == http.StatusNotModified && a.header != "":
		p.cursor = a.header
	}
}

// first — опрос без курсора: клиент ждёт опорное сообщение.
func (p *poller) first() { p.take(p.poll("")) }

// run опрашивает, пока издатели не закончили и не наступила тишина.
func (p *poller) run(published <-chan struct{}, quiet func() bool) {
	for {
		select {
		case <-published:
			if quiet() {
				return
			}
		default:
		}
		got := make(chan answer, 1)
		go func(cur string) { got <- p.poll(cur) }(p.cursor)
		var a answer
		select {
		case a = <-got:
		case <-published:
			// После конца публикаций ответа 304 (до transport.defaultPollTimeout)
			// ждать незачем.
			select {
			case a = <-got:
			case <-time.After(2 * time.Second):
				return
			}
		}
		p.take(a)
	}
}

// publisher — издатель на своём keep-alive соединении, как воркер PHP. С
// несколькими каналами раунда публикует в них по очереди.
type publisher struct {
	urls   []string
	next   int
	expiry string
	client *http.Client
}

func newPublisher(c config, channels ...string) *publisher {
	p := &publisher{
		expiry: c.expiry,
		client: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 1}},
	}
	for _, ch := range channels {
		p.urls = append(p.urls, c.base+"/bitrix/pub/?CHANNEL_ID="+ch)
	}
	return p
}

func (p *publisher) post(body string) {
	url := p.urls[p.next%len(p.urls)]
	p.next++
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		log.Fatalf("запрос публикации: %v", err)
	}
	req.Header.Set("Message-Expiry", p.expiry)
	res, err := p.client.Do(req)
	if err != nil {
		log.Fatalf("публикация: %v", err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
}
