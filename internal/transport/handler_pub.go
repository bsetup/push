package transport

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"unicode/utf8"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// headerMessageExpiry — TTL публикуемого сообщения в секундах. Заголовок, а не
// query-параметр, и читается только в текстовом режиме: в binaryMode срок
// жизни приходит полем IncomingMessage.expiry (docs/compatibility.md §2.2).
const headerMessageExpiry = "Message-Expiry"

// handlePublish — маршрут публикации: POST /pub/ в текстовом режиме
// (docs/compatibility.md §1.4). Маршрут доверенный (FR-08), защищён
// исключительно сетевой изоляцией (NFR-21).
func (s *Server) handlePublish(w http.ResponseWriter, rq *request) error {
	if binaryMode(rq.http) {
		// Тело в этом режиме — protobuf RequestBatch: получатели, срок жизни и
		// сами сообщения приходят его полями, а не из query и заголовков
		// (docs/compatibility.md §1.4). Разбор общий с маршрутом /rest/ —
		// различается только доверенность.
		return s.handleCommands(w, rq)
	}

	body, err := s.readBody(w, rq.http)
	if err != nil {
		// Тело переросло предел уже при чтении: отказ транспортный и уезжает в
		// общую точку отображения (FR-20).
		return err
	}

	// Ответ — ACK приёма, а не подтверждение доставки: PHP ставит таймаут
	// чтения в одну секунду и тело не разбирает (ADR-0004).
	ackReceipt(w, rq.log)

	// Дальше клиенту уже ничего не сообщить — ответ ушёл. Любой отказ отсюда
	// виден только в логе (NFR-13).
	if len(body) == 0 {
		// Оригинал на пустом теле просто выходит, ничего не публикуя. Пустая
		// публикация — поломка на стороне портала, и без записи в логе она не
		// оставила бы следа вовсе.
		rq.log.Warn("публиковать нечего: тело запроса пусто", slog.String("route", config.RoutePub))
		return nil
	}
	// На байты публикации проверка JSON не влияет: тело подставляется в кадр
	// как есть (ADR-0017). Её единственное следствие — запись FR-23, и делает
	// её publish, когда ядро сообщение приняло.
	if err := s.publish(rq, nodeString(body), !protocol.ValidLegacyBody(body)); err != nil {
		publishFailed(rq.log, err)
	}
	return nil
}

// warnNotJSON — предупреждение FR-23 о принятых сообщениях, чьё тело не
// разбирается как JSON. Публикуются они как есть, но браузерный клиент такое
// сообщение молча пропускает (docs/compatibility.md §6.3), и без записи потеря
// выглядела бы беспричинной. Запись делается при публикации — один раз на
// сообщение, а не на подписчика при отдаче (П7-02), — и только о принятом:
// отвергнутый моделью доверия или лимитами батч не публикуется, и недоверенный
// клиент не должен заливать журнал телами, которые никуда не уйдут. Одна запись
// на запрос с числом таких сообщений, повторы по арендатору прореживаются
// (logrepeat): портал, шлющий не JSON потоком, иначе писал бы строку на
// сообщение. Тела в журнале нет — оно принадлежит порталу (NFR-22).
func (s *Server) warnNotJSON(rq *request, messages int) {
	if messages == 0 {
		return
	}
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "not-json/"+rq.tenant.ID,
		"тело публикации не разбирается как JSON, публикуется как есть", slog.Int("messages", messages))
}

// notJSON — сколько публикуемых сообщений батча несут тело, не разбираемое
// как JSON.
func notJSON(batch *pb.RequestBatch) int {
	n := 0
	for _, r := range batch.GetRequests() {
		for _, m := range r.GetIncomingMessages().GetMessages() {
			if !protocol.ValidLegacyBody([]byte(m.GetBody())) {
				n++
			}
		}
	}
	return n
}

// publish собирает батч из одного сообщения и отдаёт его ядру. Тело запроса
// целиком становится телом сообщения, получатели берутся из query CHANNEL_ID —
// разбора тела в текстовом режиме нет вовсе (docs/compatibility.md §1.4).
// notJSON — тело не разбирается как JSON: предупреждение FR-23 пишется после
// того, как ядро сообщение приняло, как и у публикации protobuf.
func (s *Server) publish(rq *request, body string, notJSON bool) error {
	refs, err := rq.tenant.Verifier().ParseChannelID(rq.http.URL.Query().Get(paramChannelID), false)
	if err != nil {
		return err
	}

	// Ожидание исполнения идёт на контексте, отвязанном от отмены запроса.
	// Ответ уже отдан, а издатель за ним и уходит: PHP не разбирает тело и
	// закрывает соединение (ADR-0004), и net/http на это отменяет контекст
	// запроса. Исполнению отмена не страшна (ADR-0039), но обработчик обязан
	// дождаться его: остановка процесса ждёт начатые запросы, а с ними — и их
	// публикации.
	ctx := context.WithoutCancel(rq.http.Context())

	plan, err := s.core.Prepare(push.PublishRequest{
		Tenant: rq.tenant,
		Trust:  rq.trust,
		Batch: &pb.RequestBatch{Requests: []*pb.Request{{
			Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{
				Messages: []*pb.IncomingMessage{{
					Receivers: receiversOf(refs),
					Body:      body,
					Expiry:    parseExpiry(rq.http.Header.Get(headerMessageExpiry)),
				}},
			}},
		}}},
	})
	if err != nil {
		return err
	}
	if notJSON {
		s.warnNotJSON(rq, 1)
	}
	_, err = plan.Run(ctx)
	return err
}

// parseExpiry разбирает заголовок message-expiry в секунды жизни сообщения.
// Разбор повторяет parseInt(value, 10) оригинала: необязательный знак, затем
// цифры до первого нецифрового символа, — поэтому «3600abc» это 3600, а не
// отказ разбора. Отсутствующее значение, значение без цифр и значение не
// больше нуля дают 0, то есть сообщение без записи в хранилище (FR-28,
// docs/compatibility.md §2.2). Ведущие пробелы, которые пропустил бы parseInt,
// снимает net/http ещё при разборе заголовка.
func parseExpiry(raw string) uint32 {
	if raw == "" || raw[0] == '-' {
		// parseInt дал бы отрицательное значение, а оно не больше нуля.
		return 0
	}

	var value uint32
	for _, c := range []byte(strings.TrimPrefix(raw, "+")) {
		if c < '0' || c > '9' {
			// parseInt обрывается на первом нецифровом символе, а не отвергает
			// значение целиком.
			break
		}
		digit := uint32(c - '0')
		if value > (math.MaxUint32-digit)/10 {
			// Потолок expiry всё равно ниже (FR-29, limits.message_ttl):
			// считать дальше нечего, а переполнить поле uint32 схемы нельзя.
			return math.MaxUint32
		}
		value = value*10 + digit
	}
	return value
}

// receiversOf разворачивает разобранные каналы в получателей публикации:
// приватный — всегда, публичный — если он объявлен в CHANNEL_ID. Ровно так
// собирает получателей оригинал (docs/compatibility.md §3.1).
func receiversOf(refs []channel.Ref) []*pb.Receiver {
	out := make([]*pb.Receiver, 0, len(refs))
	for _, ref := range refs {
		out = append(out, &pb.Receiver{Id: ref.Private.Bytes(), IsPrivate: true})
		if ref.HasPublic {
			out = append(out, &pb.Receiver{Id: ref.Public.Bytes()})
		}
	}
	return out
}

// nodeString — тело запроса строкой так же, как его получает оригинал:
// requestBody.toString() (routing.js:123) декодирует UTF-8 и заменяет каждую
// максимальную неполную последовательность на U+FFFD (алгоритм декодера
// WHATWG). Байты не в UTF-8 как есть превращали сообщение в «ядовитое»:
// protobuf не кодирует такую строку, и хранилища на sqlite и redis его не
// записывали (П2-06, П5-13). strings.ToValidUTF8 сводит в один U+FFFD весь
// подряд идущий мусор и с оригиналом расходится: «\xc0\xaf» у Node — два
// U+FFFD.
func nodeString(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	out.Grow(len(b))
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r != utf8.RuneError {
			out.Write(b[:size])
			b = b[size:]
			continue
		}
		// Честно записанный U+FFFD сюда тоже попадает и выходит собой же:
		// его три байта — целая последовательность.
		out.WriteRune(utf8.RuneError)
		b = b[maximalSubpart(b):]
	}
	return out.String()
}

// maximalSubpart — длина максимальной части неполной последовательности в
// начале b: ведущий байт и продолжения, допустимые на своих местах (у E0, ED,
// F0, F4 — суженные границы второго байта). Байт, который не может начинать
// последовательность, — часть длиной один.
func maximalSubpart(b []byte) int {
	lo, hi := byte(0x80), byte(0xBF)
	need := 0
	switch lead := b[0]; {
	case lead >= 0xC2 && lead <= 0xDF:
		need = 1
	case lead >= 0xE0 && lead <= 0xEF:
		need = 2
		if lead == 0xE0 {
			lo = 0xA0
		}
		if lead == 0xED {
			hi = 0x9F
		}
	case lead >= 0xF0 && lead <= 0xF4:
		need = 3
		if lead == 0xF0 {
			lo = 0x90
		}
		if lead == 0xF4 {
			hi = 0x8F
		}
	default:
		return 1
	}
	n := 1
	for n <= need && n < len(b) && b[n] >= lo && b[n] <= hi {
		lo, hi = 0x80, 0xBF
		n++
	}
	return n
}
