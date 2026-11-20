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
	maxChannelsPerRequest = 100     // limit_max_channels_per_request
	maxMessagesPerRequest = 100     // limit_max_messages_per_request
	maxPayload            = 1048576 // limit_max_payload
	commandPerHit         = 100     // nginx_command_per_hit
)

// event — событие модуля: каналы получателей и тело, как его собирает
// convertMessage (module_id, command, params, extra).
type event struct {
	channels []string // приватные идентификаторы, 32 hex-символа
	id       string   // метка события в params.id — по ней считается доставка
	expiry   uint32
	// text — тело, собранное один раз: в нём момент server_time_unix, и
	// пересборка на другой секунде дала бы другое тело — сопоставление
	// принятого Request с событием по телу молча промахнулось бы.
	text string
}

// eventBody — тело события hit. Поля идут по алфавиту ключей, как их выдавало
// кодирование map[string]any, а типы без any делают отказ кодирования невозможным.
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
		// Типы тела — строки и числа, кодирование не отказывает; отказ означал бы
		// ошибку в самом харнессе.
		panic("тело события hit не кодируется: " + err.Error())
	}
	return event{channels: channels, id: id, expiry: expiry, text: string(b)}
}

func (e event) body() string { return e.text }

// outcome — исход POST издателя: статус ответа или ошибка соединения.
type outcome struct {
	status int
	err    error
}

func (o outcome) ok() bool { return o.err == nil && o.status == http.StatusOK }

// refused — процесс ответил отказом 4xx: на верный хит портала его не бывает
// ни в покое, ни при перезапуске.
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

// php — издатель портала: свой keep-alive, как воркер PHP с HttpClient.
type php struct {
	o      options
	client *http.Client
}

// newPHP — HttpClient модуля. Модуль выключает проверку сертификата при каждой
// публикации (disableSslVerification(), classes/general/pull_channel.php:678,
// lib/protobuftransport.php:44, :143), поэтому облачный портал публикует по TLS
// и на самоподписанный сертификат.
func newPHP(o options) *php {
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // G402: так публикует модуль pull, см. выше
	}
	return &php{o: o, client: &http.Client{Timeout: 10 * time.Second, Transport: tr}}
}

// requests — ProtobufTransport::convertMessages и createRequests: событие
// режется на сообщения по maxChannelsPerRequest получателей, сообщения хита
// складываются в Request, пока не кончится место (maxPayload − 200) или число
// (maxMessagesPerRequest). Модуль не сбрасывает счётчик размера при новом
// Request, и харнесс повторяет это (lib/protobuftransport.php:300-341).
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

// sendProtobuf — sendMessages: Request на RequestBatch, батч — своим POST.
// Возвращает исход POST каждого Request и сами Request'ы.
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

// sendText — CPullChannel::Send массивом каналов: группы по commandPerHit,
// каждая — SendCommand: POST с CHANNEL_ID через «/» (http_build_query
// RFC3986 кодирует его в %2F) и заголовком Message-Expiry. Возвращает группы и
// исход POST каждой.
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

// online — ProtobufTransport::getOnlineChannels: channelStats пачками по
// maxChannelsPerRequest − 1 каналов (lib/protobuftransport.php:100-121); ответ —
// ResponseBatch, онлайн — по isOnline.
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

// binaryParams — параметры бинарной публикации ProtobufTransport.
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

// receiversOf — приватные идентификаторы получателей сообщений Request.
func receiversOf(r *pb.Request) map[string][]string {
	out := map[string][]string{}
	for _, m := range r.GetIncomingMessages().GetMessages() {
		for _, rc := range m.GetReceivers() {
			out[m.GetBody()] = append(out[m.GetBody()], hex.EncodeToString(rc.GetId()))
		}
	}
	return out
}
