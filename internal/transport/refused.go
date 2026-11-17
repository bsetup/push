package transport

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

// publicationRefused пишет и считает публикацию доверенного маршрута pub,
// отвергнутую прикладным кодом: неразобранный CHANNEL_ID, тело не по схеме,
// лимиты сообщений и каналов, модель доверия (4010, 4013–4021). У портала это
// потерянное сообщение, а PHP код ответа не читает вовсе — текстовому хиту 200
// ушёл раньше отказа, а 400 protobuf никто не разбирает (ADR-0004). Поэтому
// запись — warn, видимая на уровне журнала по умолчанию, с кодом, арендатором
// и источником, и счётчик на каждый отказ (NFR-13). Портал, шлющий отвергаемое
// потоком, залил бы журнал строкой на запрос: записи прореживаются по
// арендатору и коду (internal/logrepeat), метрика не прореживается.
//
// Отказ исполнения (ErrNotExecuted) сюда не относится — его пишет ядро; отказ
// без кода (413, 408, 500) — общая точка отображения; отказ защиты публикации
// (4026) — подпись тела, которую сверил обработчик, — уходит своему следу
// (publishAuthRefused): у него свой счётчик с причиной, и второй записи об
// одном отказе нет. Недоверенные маршруты остаются на debug: их отказы —
// ошибки клиентов браузера, а не потери портала. Возвращает, записан ли
// отказ.
func (s *Server) publicationRefused(rq *request, err error) bool {
	if errors.Is(err, push.ErrNotExecuted) {
		return false
	}
	if errors.Is(err, tenant.ErrPublishUnauthorized) {
		s.publishAuthRefused(rq, err)
		return true
	}
	code, ok := protocol.CodeOf(err)
	if !ok {
		return false
	}
	id := ""
	if rq.tenant != nil {
		id = rq.tenant.ID
	}
	mode := "text"
	if rq.binary {
		mode = "protobuf"
	}
	s.metrics.PublicationRefused(id, int(code))
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, fmt.Sprintf("pub-refused/%s/%d", id, code),
		"публикация доверенного маршрута отвергнута",
		slog.Int("code", int(code)), slog.String("tenant", id), slog.String("mode", mode),
		slog.String("client", clientText(rq.client)), slog.Any("error", err))
	return true
}

// rateLimited сообщает об отказе ограничителя частоты (ADR-0018, ADR-0058):
// эксплуатант, включивший rate_limit_*, иначе не узнал бы, срабатывает ли
// порог, — код 4029 общая точка отображения пишет только на debug.
// Метрика — каждый отказ по классу маршрута, журнал — warn одной записью на
// окно по арендатору и классу: клиент сверх порога шлёт запросы потоком, и
// строка на запрос выбирала бы предел journald (NFR-14). Отказ публикации
// портала (POST /pub/) пишет publicationRefused — со своим счётчиком по коду,
// — и второй записи об одном отказе нет. Зовут обвязка запроса и читатель
// кадров команд WebSocket — кадр списывает токен из той же корзины.
func (s *Server) rateLimited(rq *request, sp spec, err error) {
	if !errors.Is(err, push.ErrTooManyRequests) {
		return
	}
	class := sp.class.String()
	s.metrics.RateLimited(class)
	if sp.name == config.RoutePub && rq.http.Method == http.MethodPost && s.publicationRefused(rq, err) {
		return
	}
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "rate/"+rq.tenant.ID+"/"+class,
		"запрос отклонён ограничителем частоты",
		slog.String("route", sp.name), slog.String("class", class),
		slog.String("tenant", rq.tenant.ID), slog.String("client", clientText(rq.client)))
}
