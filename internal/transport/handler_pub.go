package transport

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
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
	if rq.http.URL.Query().Get(paramBinaryMode) == "true" {
		// Тело в этом режиме — protobuf RequestBatch, и разбор его приходит
		// вместе с маршрутом /rest/ в шаге 8. Опубликовать эти байты как текст
		// значило бы разослать подписчикам бинарный мусор под видом сообщения,
		// поэтому здесь честный отказ, а не тихая подмена формата (FR-21).
		rq.log.Warn("binaryMode на публикации ещё не реализован",
			slog.String("route", config.RoutePub), slog.Int("step", 8))
		writeText(w, http.StatusNotImplemented, "")
		return nil
	}

	body, err := io.ReadAll(rq.http.Body)
	if err != nil {
		// Тело переросло предел уже при чтении: отказ транспортный и уезжает в
		// общую точку отображения (FR-20).
		return err
	}

	// Длина ставится явно: ответ уходит раньше возврата обработчика, а
	// net/http, не зная размера тела заранее, перешёл бы на chunked — и клиент
	// ждал бы закрывающий кусок до конца публикации, то есть ровно того, чего
	// ждать не должен.
	w.Header().Set(headerContentLength, "0")

	// Ответ — ACK приёма, а не подтверждение доставки: PHP ставит таймаут
	// чтения в одну секунду и тело не разбирает (ADR-0004).
	writeText(w, http.StatusOK, "")
	if err := http.NewResponseController(w).Flush(); err != nil {
		// Без явной отправки ответ пролежал бы в буфере соединения до возврата
		// обработчика, то есть до конца публикации: задержка хранилища или шины
		// превратилась бы в задержку ACK — ровно в то, ради чего написан
		// ADR-0004. Молчать о неудаче нельзя (NFR-13).
		rq.log.Warn("ответ публикации не удалось отправить немедленно", slog.Any("error", err))
	}

	// Дальше клиенту уже ничего не сообщить — ответ ушёл. Любой отказ отсюда
	// виден только в логе (NFR-13).
	if len(body) == 0 {
		// Оригинал на пустом теле просто выходит, ничего не публикуя. Пустая
		// публикация — поломка на стороне портала, и без записи в логе она не
		// оставила бы следа вовсе.
		rq.log.Warn("публиковать нечего: тело запроса пусто", slog.String("route", config.RoutePub))
		return nil
	}
	if !json.Valid(body) {
		// На байты публикации проверка не влияет: тело подставляется в кадр как
		// есть (ADR-0017). Её единственное следствие — эта запись, и делается
		// она здесь, на приёме, а не только при отдаче подписчику: невалидный
		// JSON браузерный клиент молча пропускает (docs/compatibility.md §6.3),
		// и без предупреждения потеря сообщения выглядела бы беспричинной
		// (FR-23). Само тело в лог не идёт — оно принадлежит порталу (NFR-22).
		rq.log.Warn("тело публикации не разбирается как JSON, публикуется как есть",
			slog.Int("body_bytes", len(body)))
	}
	if err := s.publish(rq, string(body)); err != nil {
		rq.log.Error("публикация не состоялась", slog.Any("error", err))
	}
	return nil
}

// publish собирает батч из одного сообщения и отдаёт его ядру. Тело запроса
// целиком становится телом сообщения, получатели берутся из query CHANNEL_ID —
// разбора тела в текстовом режиме нет вовсе (docs/compatibility.md §1.4).
func (s *Server) publish(rq *request, body string) error {
	refs, err := rq.tenant.Verifier().ParseChannelID(rq.http.URL.Query().Get(paramChannelID), false)
	if err != nil {
		return err
	}

	// Публикация идёт на контексте, отвязанном от отмены запроса. Ответ уже
	// отдан, а издатель за ним и уходит: PHP не разбирает тело и закрывает
	// соединение (ADR-0004), net/http на это отменяет контекст запроса — и
	// сообщение терялось бы ровно там, где узнать об этом некому. Значения
	// контекста (логгер с request_id) сохраняются, как и у отложенной записи в
	// хранилище.
	ctx := context.WithoutCancel(rq.http.Context())

	_, err = s.core.Publish(ctx, push.PublishRequest{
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
