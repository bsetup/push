package transport

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"strings"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

// headerMessageExpiry — TTL публикуемого сообщения в секундах. Заголовок, а не
// query-параметр, и читается только в текстовом режиме: в binaryMode срок
// жизни приходит полем IncomingMessage.expiry (docs/compatibility.md §2.2).
const headerMessageExpiry = "Message-Expiry"

// handlePublish — маршрут публикации: POST /pub/ в текстовом режиме
// (docs/compatibility.md §1.4). Маршрут доверенный (FR-08); право
// публиковать в арендатора проверила обвязка до обработчика — способом защиты
// самого арендатора: сетью, паролем Basic или подписью (FR-59, ADR-0075,
// ADR-0076). Подпись тела облачного режима сверяется здесь, когда тело
// прочитано, — до подтверждения приёма: отказ 4026 ещё виден в ответе.
func (s *Server) handlePublish(w http.ResponseWriter, rq *request) error {
	if rq.binary {
		// Тело в этом режиме — protobuf RequestBatch: получатели, срок жизни и
		// сами сообщения приходят его полями, а не из query и заголовков
		// (docs/compatibility.md §1.4). Разбор общий с маршрутом /rest/ —
		// различается только доверенность.
		err := s.handleCommands(w, rq)
		if err != nil {
			// Отказ отвечает своим кодом, как и прежде, но PHP его не читает:
			// без записи warn и счётчика потеря была бы видна только на debug.
			s.publicationRefused(rq, err)
		}
		return err
	}

	body, err := s.readBody(w, rq.http)
	if err != nil {
		// Тело переросло предел уже при чтении: отказ транспортный и уезжает в
		// общую точку отображения (FR-20).
		return err
	}
	// Подпись — над сырыми байтами тела, пустого тоже (схема №4, ADR-0076,
	// п. 6); у обычного арендатора тело не подписано, и проверять нечего.
	if err := tenant.VerifyPublication(rq.tenant, rq.signature, body); err != nil {
		s.publicationRefused(rq, err)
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
	// как есть (ADR-0017). Её единственное следствие у доверенного маршрута —
	// запись FR-23, и делает её publish, когда ядро сообщение приняло.
	if err := s.publish(rq, nodeString(body)); err != nil &&
		!s.publicationRefused(rq, err) {
		publishFailed(rq.log, err)
	}
	return nil
}

// warnNotJSON — предупреждение FR-23 о принятых сообщениях, чьё тело не
// разбирается как JSON. Публикуются они как есть, но браузерный клиент такое
// сообщение молча пропускает (docs/compatibility.md §6.3), и без записи потеря
// выглядела бы беспричинной. Такие сообщения бывают только у доверенного
// /pub/: недоверенному ядро их отвергает кодом 4013 (ADR-0057). Число считает
// ядро — один раз на сообщение и только о принятом (push.Plan.NotJSON): отказ
// модели доверия или лимитов приходит раньше, и публиковать нечего. Одна запись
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

// publish собирает батч из одного сообщения и отдаёт его ядру. Тело запроса
// целиком становится телом сообщения, получатели берутся из query CHANNEL_ID —
// разбора тела в текстовом режиме нет вовсе (docs/compatibility.md §1.4).
// Предупреждение FR-23 о теле не JSON пишется после того, как ядро сообщение
// приняло, как и у публикации protobuf.
func (s *Server) publish(rq *request, body string) error {
	refs, err := rq.tenant.Verifier().ParseChannelID(rq.query.Get(paramChannelID), false)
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
	s.warnNotJSON(rq, plan.NotJSON())
	_, err = plan.Run(ctx)
	return err
}

// parseExpiry разбирает заголовок message-expiry в секунды жизни сообщения.
// Разбор повторяет parseInt(value, 10) оригинала: необязательный знак, затем
// цифры до первого нецифрового символа, — поэтому «3600abc» это 3600, а не
// отказ разбора. Отсутствующее значение, значение без цифр и значение не
// больше нуля дают 0, то есть сообщение без записи в хранилище (FR-28,
// docs/compatibility.md §2.2). Ведущие пробельные символы parseInt пропускает
// в любой смеси; в значении заголовка из них бывают пробел, табуляция и байт
// 0xA0 — в latin1-строке заголовка у Node это NBSP. net/http
// снимает пробел и табуляцию только с самого края, и «\xa0 1» доходит сюда
// целиком: у оригинала это 1 (находка FuzzParseExpiryVsJS).
// Управляющие символы net/http отвергает ещё при разборе заголовка.
func parseExpiry(raw string) uint32 {
	for raw != "" && (raw[0] == 0xa0 || raw[0] == ' ' || raw[0] == '\t') {
		// Побайтно: strings.TrimLeft читает cutset рунами, и невалидный
		// байт 0xA0 в нём совпал бы с любым невалидным байтом значения.
		raw = raw[1:]
	}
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
