//go:build harness

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/protocol/pb"
)

// Значения по умолчанию модуля pull (pull 26.100, default_option.php:27, 38-40).
const (
	maxChannelsPerRequest = 100
	maxMessagesPerRequest = 100
	maxPayload            = 1048576
	commandPerHit         = 100
)

type event struct {
	channels []string
	id       string
	expiry   uint32
	// text собирается один раз: server_time_unix изменит тело при пересборке
	// и помешает сопоставить принятый Request с событием.
	text string
}

// Поля упорядочены как ключи map; конкретные типы исключают
// ошибку кодирования.
type eventBody struct {
	Command  string      `json:"command"`
	Extra    eventExtra  `json:"extra"`
	ModuleID string      `json:"module_id"`
	Params   eventParams `json:"params"`
}

type eventParams struct {
	ID string `json:"id"`
}

type eventExtra struct {
	RevisionWeb    int   `json:"revision_web"`
	ServerTimeUnix int64 `json:"server_time_unix"`
}

func newEvent(channels []string, id string, expiry uint32) event {
	b, err := json.Marshal(eventBody{
		Command:  "hit",
		Extra:    eventExtra{RevisionWeb: 19, ServerTimeUnix: time.Now().Unix()},
		ModuleID: "accept",
		Params:   eventParams{ID: id},
	})
	if err != nil {
		panic("тело события hit не кодируется: " + err.Error())
	}
	return event{channels: channels, id: id, expiry: expiry, text: string(b)}
}

func (e event) body() string { return e.text }

type outcome struct {
	status int
	err    error
}

func (o outcome) ok() bool { return o.err == nil && o.status == http.StatusOK }

// Отказ 4xx на верный хит портала недопустим даже при перезапуске.
func (o outcome) refused() bool {
	return o.err == nil && o.status >= http.StatusBadRequest && o.status < http.StatusInternalServerError
}

func (o outcome) String() string {
	var ue *url.Error
	if errors.As(o.err, &ue) {
		return ue.Op + ": " + ue.Err.Error() // без адреса: CHANNEL_ID в нём — сотня каналов
	}
	if o.err != nil {
		return o.err.Error()
	}
	return strconv.Itoa(o.status)
}

type php struct {
	o      options
	client *http.Client
}

// Модуль отключает проверку сертификата публикации
// (pull 26.100, classes/general/pull_channel.php:678; lib/protobuftransport.php:44,143).
func newPHP(o options) *php {
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // G402: так публикует модуль pull, см. выше
	}
	return &php{o: o, client: &http.Client{Timeout: 10 * time.Second, Transport: tr}}
}

// Модуль не сбрасывает счётчик размера при новом Request
// (lib/protobuftransport.php:300-341).
func requests(events []event) []*pb.Request {
	var msgs []*pb.IncomingMessage
	for _, e := range events {
		body := e.body()
		var receivers []*pb.Receiver
		flush := func() {
			msgs = append(msgs, &pb.IncomingMessage{Receivers: receivers, Expiry: e.expiry, Body: body, Type: "accept_hit"})
			receivers = nil
		}
		for _, ch := range e.channels {
			id, _ := hex.DecodeString(ch)
			receivers = append(receivers, &pb.Receiver{IsPrivate: true, Id: id})
			if len(receivers) == maxChannelsPerRequest {
				flush()
			}
		}
		if len(receivers) > 0 {
			flush()
		}
	}

	var out []*pb.Request
	var batch []*pb.IncomingMessage
	size := 0
	finalize := func() {
		out = append(out, &pb.Request{Command: &pb.Request_IncomingMessages{
			IncomingMessages: &pb.IncomingMessagesRequest{Messages: batch}}})
		batch = nil
	}
	for _, m := range msgs {
		n := proto.Size(m)
		if size+n >= maxPayload-200 || len(batch) >= maxMessagesPerRequest {
			finalize()
			n = 0
		}
		batch = append(batch, m)
		size += n
	}
	if len(batch) > 0 {
		finalize()
	}
	return out
}

func (p *php) sendProtobuf(events []event) ([]outcome, []*pb.Request, error) {
	reqs := requests(events)
	accepted := make([]outcome, len(reqs))
	for i, r := range reqs {
		raw, err := proto.Marshal(&pb.RequestBatch{Requests: []*pb.Request{r}})
		if err != nil {
			return nil, nil, err
		}
		status, _, err := p.post(p.o.publishTarget(p.binaryParams(), raw), raw, nil)
		accepted[i] = outcome{status: status, err: err}
	}
	return accepted, reqs, nil
}

func (p *php) sendText(e event) ([][]string, []outcome) {
	var groups [][]string
	for i := 0; i < len(e.channels); i += commandPerHit {
		groups = append(groups, e.channels[i:min(i+commandPerHit, len(e.channels))])
	}
	accepted := make([]outcome, len(groups))
	header := http.Header{"Message-Expiry": {strconv.FormatUint(uint64(e.expiry), 10)}}
	for i, g := range groups {
		target := p.o.publishTarget("CHANNEL_ID="+url.QueryEscape(strings.Join(g, "/")), []byte(e.body()))
		status, _, err := p.post(target, []byte(e.body()), header)
		accepted[i] = outcome{status: status, err: err}
	}
	return groups, accepted
}

// Модуль запрашивает не более maxChannelsPerRequest − 1 каналов
// (lib/protobuftransport.php:100-121).
func (p *php) online(channels []string) (map[string]bool, error) {
	var list []*pb.ChannelId
	for _, ch := range channels {
		id, _ := hex.DecodeString(ch)
		list = append(list, &pb.ChannelId{Id: id, IsPrivate: true})
	}
	out := map[string]bool{}
	for i := 0; i < len(list); i += maxChannelsPerRequest - 1 {
		part := list[i:min(i+maxChannelsPerRequest-1, len(list))]
		raw, _ := proto.Marshal(&pb.RequestBatch{Requests: []*pb.Request{{
			Command: &pb.Request_ChannelStats{ChannelStats: &pb.ChannelStatsRequest{Channels: part}}}}})
		status, body, err := p.post(p.o.publishTarget(p.binaryParams(), raw), raw, nil)
		if err != nil || status != http.StatusOK {
			return nil, fmt.Errorf("channelStats: статус %d, %v: %q", status, err, body)
		}
		var batch pb.ResponseBatch
		if err := proto.Unmarshal(body, &batch); err != nil || len(batch.GetResponses()) == 0 {
			return nil, fmt.Errorf("channelStats: ответ не ResponseBatch: %v", err)
		}
		for _, st := range batch.GetResponses()[0].GetChannelStats().GetChannels() {
			if st.GetIsOnline() {
				out[hex.EncodeToString(st.GetId())] = true
			}
		}
	}
	return out, nil
}

func (p *php) binaryParams() string {
	return "binaryMode=true&hostname=" + url.QueryEscape(p.o.hostname)
}

func (p *php) post(target string, body []byte, header http.Header) (int, []byte, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	res, err := p.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	return res.StatusCode, raw, err
}

func receiversOf(r *pb.Request) map[string][]string {
	out := map[string][]string{}
	for _, m := range r.GetIncomingMessages().GetMessages() {
		for _, rc := range m.GetReceivers() {
			out[m.GetBody()] = append(out[m.GetBody()], hex.EncodeToString(rc.GetId()))
		}
	}
	return out
}
