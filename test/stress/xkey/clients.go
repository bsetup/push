//go:build harness

package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"bsetup-push/internal/protocol"
)

// delivered — что увидел клиент: тела, повторы и mid в порядке доставки.
type delivered struct {
	mu       sync.Mutex
	bodies   map[string]int
	mids     map[string]string
	max      string
	inverted int
	dups     int
	maxResp  int
}

func (d *delivered) add(mid, body string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.bodies == nil {
		d.bodies, d.mids = map[string]int{}, map[string]string{}
	}
	d.bodies[body]++
	d.mids[body] = mid
	if d.bodies[body] > 1 {
		d.dups++
	}
	if mid < d.max {
		d.inverted++
	}
	if mid > d.max {
		d.max = mid
	}
}

func (d *delivered) has(b string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.bodies[b] > 0
}

// score — итог клиента: потери (и первые пять потерянных), инверсии, повторы.
type score struct {
	lost, inverted, dups int
	missing              []string
}

func (d *delivered) score(want []string) score {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := score{inverted: d.inverted, dups: d.dups}
	for _, b := range want {
		if d.bodies[b] == 0 {
			s.lost++
			if len(s.missing) < 5 {
				s.missing = append(s.missing, b)
			}
		}
	}
	return s
}

// resp — ответ long-polling с событиями: курсор запроса и что пришло.
type resp struct {
	cursor string
	mids   []string
	bodies []string
}

// poller — клиент long-polling по правилу pull.js: курсор — mid последнего
// события ответа, на 304 — Last-Message-Id.
type poller struct {
	url    string
	client *http.Client
	cursor string
	d      delivered
	log    []resp
}

func newPoller(url string) *poller {
	return &poller{url: url, client: &http.Client{Timeout: 60 * time.Second,
		Transport: &http.Transport{MaxIdleConnsPerHost: 4}}}
}

func (p *poller) poll() (int, []protocol.LegacyFrame, string) {
	u := p.url
	if p.cursor != "" {
		u += "&mid=" + p.cursor
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, u, nil)
	if err != nil {
		log.Fatalf("запрос опроса: %v", err)
	}
	res, err := p.client.Do(req)
	if err != nil {
		log.Fatalf("опрос: %v", err)
	}
	raw, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
		fr, err := protocol.DecodeLegacy(string(raw))
		if err != nil {
			log.Fatalf("разбор ответа: %v", err)
		}
		return res.StatusCode, fr, res.Header.Get("Last-Message-Id")
	case http.StatusNotModified:
		return res.StatusCode, nil, res.Header.Get("Last-Message-Id")
	default:
		log.Fatalf("опрос: статус %d %s", res.StatusCode, raw)
	}
	return 0, nil, ""
}

func (p *poller) take(status int, fr []protocol.LegacyFrame, hdr string) {
	switch {
	case status == http.StatusOK && len(fr) > 0:
		p.d.mu.Lock()
		p.d.maxResp = max(p.d.maxResp, len(fr))
		p.d.mu.Unlock()
		r := resp{cursor: p.cursor}
		for _, f := range fr {
			p.d.add(f.MID.String(), f.Text)
			r.mids = append(r.mids, f.MID.String())
			r.bodies = append(r.bodies, f.Text)
		}
		p.log = append(p.log, r)
		p.cursor = fr[len(fr)-1].MID.String()
	case status == http.StatusNotModified && hdr != "":
		p.cursor = hdr
	}
}

// run опрашивает, пока после конца публикаций (published) не наступит тишина
// (quiet); висящий опрос после конца публикаций ждёт не дольше двух секунд.
func (p *poller) run(published <-chan struct{}, quiet func() bool) {
	for {
		select {
		case <-published:
			if quiet() {
				return
			}
		default:
		}
		got := make(chan struct{})
		var status int
		var fr []protocol.LegacyFrame
		var hdr string
		go func() { status, fr, hdr = p.poll(); close(got) }()
		select {
		case <-got:
		case <-published:
			select {
			case <-got:
			case <-time.After(2 * time.Second):
				return
			}
		}
		p.take(status, fr, hdr)
	}
}

// wsClient — подписчик WebSocket; немой (count = false) только читает.
type wsClient struct {
	d    delivered
	conn *websocket.Conn
	last chan struct{}
	done chan struct{}
}

func startWS(base, channelID string, count bool) *wsClient {
	url := "ws" + strings.TrimPrefix(base, "http") + "/bitrix/subws/?CHANNEL_ID=" + channelID
	conn, res, err := websocket.Dial(context.Background(), url, nil)
	if err != nil {
		log.Fatalf("WebSocket: %v", err)
	}
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
	conn.SetReadLimit(1 << 24)
	c := &wsClient{conn: conn, last: make(chan struct{}, 1), done: make(chan struct{})}
	go func() {
		defer close(c.done)
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			if !count {
				continue
			}
			fr, err := protocol.DecodeLegacy(string(data))
			if err != nil {
				log.Printf("кадр WebSocket: %v", err)
				return
			}
			for _, f := range fr {
				c.d.add(f.MID.String(), f.Text)
			}
			select {
			case c.last <- struct{}{}:
			default:
			}
		}
	}()
	return c
}

// waitFor ждёт, пока подписчик получит всё опубликованное, не дольше limit.
func (c *wsClient) waitFor(want []string, limit time.Duration) {
	deadline := time.After(limit)
	for {
		missing := false
		for _, x := range want {
			if !c.d.has(x) {
				missing = true
				break
			}
		}
		if !missing {
			return
		}
		select {
		case <-c.last:
		case <-deadline:
			return
		}
	}
}

func (c *wsClient) close() { _ = c.conn.CloseNow() }
