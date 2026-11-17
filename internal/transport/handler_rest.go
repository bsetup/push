package transport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

// handleCommands — приём команд protobuf: маршрут /rest/ целиком и /pub/ в
// режиме binaryMode=true. Маршруты отличаются только доверенностью и источником
// отправителя (FR-08, FR-12); формат тела, порядок проверок и форма ответа у
// них общие (docs/compatibility.md §1.4, §1.6).
//
// Порядок повторяет оригинал: размер тела (413) → публичный канал соединения
// (4012) → разбор тела (4013) → модель доверия и лимиты (4014–4021). Публичный
// канал проверяется до чтения тела: ответ ясен из query, а тело
// недоверенного клиента незачем читать ради отказа (ADR-0045).
// Объявленная длина сверх предела по-прежнему даёт 413 раньше — её проверяет
// обвязка, — а тело без объявленной длины у соединения без публичного канала
// теперь получает 4012, не будучи прочитанным. У /pub/ облачного режима между
// чтением тела и разбором — подпись кадра (4026), как у оригинала в cloudMode
// (routing.js:97).
func (s *Server) handleCommands(w http.ResponseWriter, rq *request) error {
	sender, err := s.senderOf(rq)
	if err != nil {
		return err
	}

	body, err := s.readBody(w, rq.http)
	if err != nil {
		// Тело переросло предел или не дочитано в срок: отказ транспортный и
		// уезжает в общую точку отображения (FR-20).
		return err
	}
	// Публикация /pub/ облачного режима подписана над сырыми байтами кадра —
	// сверка до разбора (ADR-0076, п. 6). /rest/ и кадры WebSocket тела не
	// подписывают: их проверяют подписи каналов.
	if rq.trust == push.Trusted {
		if err = tenant.VerifyPublication(rq.tenant, rq.signature, body); err != nil {
			return err
		}
	}

	batch := &pb.RequestBatch{}
	if err = protocol.DecodeFrame(body, batch); err != nil {
		// Само тело в текст ошибки не попадает — оно принадлежит порталу
		// (NFR-22); ошибка protobuf его и не содержит.
		return fmt.Errorf("%w: %v", push.ErrWrongRequestData, err)
	}

	plan, err := s.core.Prepare(push.PublishRequest{
		Tenant: rq.tenant,
		Trust:  rq.trust,
		Batch:  batch,
		Sender: sender,
	})
	if err != nil {
		return err
	}
	s.warnNotJSON(rq, plan.NotJSON())

	// Чем отвечать, решает состав батча, а не маршрут: у команд с ответом это
	// кадр ResponseBatch после исполнения, у публикации — подтверждение приёма
	// до него (ADR-0004, ADR-0022).
	if plan.HasAnswer() {
		return answer(w, rq, plan)
	}
	return acknowledge(w, rq, plan)
}

// answer исполняет батч и отдаёт кадр ответа. Ожидание отменяет уход клиента:
// ответ ещё не отправлен, и ушедшему клиенту писать станет некому, — но не
// остановка процесса (workContext). Публикующая часть батча от отмены не
// зависит — она уже в конвейере арендатора и исполнится без ожидающего
// (ADR-0039).
func answer(w http.ResponseWriter, rq *request, plan *push.Plan) error {
	ctx, cancel := workContext(rq.http)
	defer cancel()
	batch, err := plan.Run(ctx)
	if err != nil {
		if ctx.Err() != nil {
			// Клиент ушёл, не дождавшись ответа: это не отказ сервера, и
			// писать отказ уровня error значило бы лгать журналу.
			rq.log.Debug("клиент ушёл до ответа на батч", slog.Any("error", err))
			return nil
		}
		return err
	}

	data, err := protocol.EncodeFrame(batch)
	if err != nil {
		return err
	}
	// Раз план объявил ответ, клиент ждёт тело именно этой формы — кадр
	// ResponseBatch, а не подтверждение приёма.
	writeFrame(w, data)
	return nil
}

// acknowledge подтверждает приём и лишь затем исполняет батч. Порядок — из
// оригинала: connection.close(200) стоит после проверки сообщений и до
// публикации (ADR-0004).
func acknowledge(w http.ResponseWriter, rq *request, plan *push.Plan) error {
	ackReceipt(w, rq.log)

	// Ожидание исполнения идёт на контексте, отвязанном от отмены запроса:
	// издатель уходит сразу за ответом, но обработчик держится до конца
	// исполнения — так остановка процесса, ждущая начатые запросы, дожидается
	// и их публикаций. Само исполнение отмене ожидающего неподвластно
	// (ADR-0039).
	if _, err := plan.Run(context.WithoutCancel(rq.http.Context())); err != nil {
		// Ответ уже ушёл, второго статуса в него не вписать: отказ виден только
		// в логе (NFR-13).
		publishFailed(rq.log, err)
	}
	return nil
}

// publishFailed пишет отказ публикации, о котором издатель уже не узнает:
// ответ ушёл раньше исполнения (ADR-0004) или не предусмотрен вовсе
// (WebSocket). Отказ исполнения ядро записало в журнал само — одной записью
// на окно по арендатору, — и запрос добавляет к ней только свой
// request_id на уровне debug; отказ, известный лишь здесь (неразобранный
// CHANNEL_ID текстовой публикации), — запись уровня error (NFR-13).
func publishFailed(log *slog.Logger, err error) {
	if errors.Is(err, push.ErrNotExecuted) {
		log.Debug("публикация не состоялась", slog.Any("error", err))
		return
	}
	log.Error("публикация не состоялась", slog.Any("error", err))
}

// senderOf — публичный канал соединения, который сервер подставит в Sender.id
// недоверенного источника (FR-12). Доверенному он не нужен: отправителем
// становится BACKEND, а CHANNEL_ID на бинарной публикации не читается вовсе —
// получатели приходят полем сообщения.
//
// Отсутствие публичного канала — отказ 4012, и он обязан случиться раньше
// разбора тела: у оригинала эта проверка стоит до декодирования, и приёмочный
// вектор шлёт на /rest/ заведомо неразбираемое тело, ожидая именно 4012
// (docs/compatibility.md §5.2). Сюда же сходится всякая беда с CHANNEL_ID:
// список, не прошедший грамматику или подпись, отбрасывается целиком (FR-03), и
// публичного канала после этого всё равно нет (§3.5).
func (s *Server) senderOf(rq *request) (channel.ID, error) {
	if rq.trust == push.Trusted {
		return channel.ID{}, nil
	}

	refs, err := rq.tenant.Verifier().ParseChannelID(rq.query.Get(paramChannelID), true)
	if err == nil {
		if id := publicOf(refs); !id.IsZero() {
			return id, nil
		}
		err = errors.New("публичной части нет ни у одного канала списка")
	}

	// Код отказа причины не несёт, а общая точка отображения пишет коды уровнем
	// debug: без этой записи 4012 не оставил бы в журнале ни следа (NFR-13).
	// Идентификаторы каналов в неё не идут — знание приватного id равно праву
	// читать канал (NFR-22), и ParseChannelID их в текст ошибки не кладёт.
	// Маршрут открыт наружу и подписи не требует: журнал получает одну запись
	// на окно по арендатору, метрика — каждый отказ.
	s.metrics.ClientInputRejected(InputNoPublicChannel)
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "rest-4012/"+rq.tenant.ID,
		"публичный канал соединения не определён", slog.Any("error", err))
	return channel.ID{}, fmt.Errorf("%w: %v", push.ErrPublicChannelRequired, err)
}
