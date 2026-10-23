package transport

import (
	"errors"
	"log/slog"
	"net/http"
	"net/netip"

	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

// Query-параметры, которые разбирает транспорт. Остальные (`hostname`,
// `testKey`, `tag`, `time`, `revision`) принимаются и игнорируются, как и у
// оригинала (docs/compatibility.md §2.1).
const (
	paramChannelID  = "CHANNEL_ID"
	paramClientID   = "clientId"
	paramMessageID  = "mid"
	paramBinaryMode = "binaryMode"
	paramToken      = "token"
	paramJSONRPC    = "jsonRpc"
)

// binaryMode сообщает, что запрос идёт в режиме protobuf. Сравнение строгое:
// «True», «1» и любое другое значение — это отсутствие параметра. Режим
// определяется только query и никогда Content-Type — PHP его не выставляет
// вовсе (FR-21, docs/compatibility.md §2.1).
func binaryMode(r *http.Request) bool {
	return searchParams(r).Get(paramBinaryMode) == "true"
}

// spec — свойства маршрута, от которых зависит обвязка запроса. Доверенность
// маршрута (FR-08) здесь же: обработчики шагов 7 и 8 берут её отсюда, а не
// решают заново.
type spec struct {
	name       string
	trust      push.Trust
	class      push.RateClass
	limited    bool
	needTenant bool
}

// request — разобранный запрос: то, что обвязка вычислила один раз и передала
// обработчику, чтобы тот не пересобирал это сам.
type request struct {
	http   *http.Request
	tenant *tenant.Tenant
	client netip.Addr
	log    *slog.Logger
	trust  push.Trust
}

// handlerFunc — обработчик маршрута. Ошибку он возвращает, а не отображает:
// перевод ошибки в код живёт единственной точкой (NFR-12).
type handlerFunc func(w http.ResponseWriter, rq *request) error

// route обвязывает обработчик маршрута общими проверками. Порядок значим и
// выбран так:
//
//  1. request_id — чтобы в логе была видна даже самая ранняя отбраковка (NFR-15);
//  2. CORS-preflight — безусловен: провалившийся preflight закрывает браузеру и
//     сам запрос, поэтому он отвечает раньше любых проверок (FR-19). OPTIONS
//     сюда доходит только на маршруте sub: у остальных его нет в ключе
//     роутера, и он получает 404 (docs/compatibility.md §1.1);
//  3. арендатор — резолвится рано, потому что от него зависит порог
//     max_payload (FR-44); сам отказ резолюции откладывается, так как 413 и
//     4001 транспортные и обязаны отвечать раньше прикладных кодов арендатора;
//  4. размер тела — 413 до входа в разбор (FR-20, docs/compatibility.md §5.1);
//  5. признаки протокола v5 — до передачи в ядро (FR-48, ADR-0011);
//  6. отложенный отказ резолюции арендатора — 4025/4036 (FR-45);
//  7. частота запросов — 4029 (FR-36, ADR-0018);
//  8. обработчик.
func (s *Server) route(sp spec, h handlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := WithRequestID(r.Context(), s.log, newRequestID())
		r = r.WithContext(ctx)
		log := Logger(ctx)

		if r.Method == http.MethodOptions {
			writePreflight(w)
			return
		}

		client := clientAddr(r, s.trusted)

		var (
			tn        *tenant.Tenant
			tenantErr error
		)
		if sp.needTenant {
			tn, tenantErr = s.tenants.Resolve(ctx, searchParams(r).Get(paramClientID), r.Host)
		}

		if !s.checkPayload(w, r, log, sp, tn) {
			return
		}
		if s.rejectProtocolV5(w, r, log, sp, client) {
			return
		}
		if tenantErr != nil {
			// Отказ резолюции считается здесь, а не в общей точке отображения:
			// код там один на все отказы, а тревога поднимается именно на
			// рассинхроне Host/clientId портала (FR-45, NFR-16).
			if code, ok := protocol.CodeOf(tenantErr); ok {
				s.metrics.TenantRejected(int(code))
			}
			s.fail(w, log, tenantErr)
			return
		}
		if sp.limited {
			if err := s.core.Allow(tn, sp.class, clientKey(client)); err != nil {
				if sp.name == config.RoutePub && r.Method == http.MethodPost {
					s.publicationRefused(r, log, tn, client, err)
				}
				s.fail(w, log, err)
				return
			}
		}

		if err := h(w, &request{http: r, tenant: tn, client: client, log: log, trust: sp.trust}); err != nil {
			s.failRequest(w, r, tn, log, err)
		}
	})
}

// checkPayload отбраковывает слишком большое тело до любого разбора (FR-20).
// Объявленная длина проверяется здесь, а тело сверх предела без объявленной
// длины (Transfer-Encoding: chunked) отсекает http.MaxBytesReader уже при
// чтении — его ошибка доезжает до fail и превращается в тот же 413. В обоих
// случаях ответ уходит, когда прочитан limit+1 байт тела, как у оригинала:
// тот копит тело до превышения предела и лишь тогда отвечает 413 и рвёт
// соединение (routing.js:302-318). Ответ по одной объявленной длине клиент,
// пишущий тело целиком до чтения ответа, получал обрывом записи вместо 413
// (аудит П2-05).
func (s *Server) checkPayload(w http.ResponseWriter, r *http.Request, log *slog.Logger, sp spec, tn *tenant.Tenant) bool {
	limit := int64(s.core.MaxPayload(tn))
	if r.ContentLength > limit {
		// Соединение рвётся принудительно: хвост тела сверх limit+1 байт мы
		// не читаем, а оставленный в сокете, он сбил бы разбор следующего
		// запроса на том же keep-alive (docs/compatibility.md §5.1).
		w.Header().Set(headerConnection, "close")
		s.drain(w, r, limit+1)
		if !diagnostic(r, tn) {
			log.Warn("тело запроса больше предела",
				slog.String("route", sp.name), slog.Int64("bytes", r.ContentLength), slog.Int64("limit", limit))
		}
		writeText(w, http.StatusRequestEntityTooLarge, "")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	return true
}

// diagnostic отвечает, предъявил ли запрос диагностический ключ: подписан ли им
// CHANNEL_ID (FR-53, docs/configuration.md §5). Единственный эффект пометки —
// подавление записи в лог об отказе по размеру тела, поэтому и спрашивается она
// только на этом пути: нагрузочный стенд не должен засорять журнал, а сам отказ
// остаётся отказом.
//
// Оригинал сверял query-параметр testKey с config.debug.testConnectionKey
// (routing.js:313-314); у нас пометку даёт подпись, а не значение в query, —
// параметр testKey принимается и игнорируется (docs/compatibility.md §2.1).
func diagnostic(r *http.Request, tn *tenant.Tenant) bool {
	if tn == nil {
		return false
	}
	return tn.Verifier().Diagnostic(searchParams(r).Get(paramChannelID))
}

// rejectProtocolV5 отвергает запрос с признаками пятой версии протокола
// (ADR-0011). Проверка едина для всех маршрутов и обоих транспортов и стоит до
// передачи в ядро; тихая обработка такого запроса как v4 маскировала бы
// рассинхрон настройки портала.
func (s *Server) rejectProtocolV5(w http.ResponseWriter, r *http.Request, log *slog.Logger, sp spec, client netip.Addr) bool {
	q := searchParams(r)
	marker := ""
	switch {
	case q.Get(paramToken) != "":
		marker = paramToken
	case q.Get(paramJSONRPC) == "true":
		marker = paramJSONRPC
	default:
		return false
	}

	// Портал с включённым v5 шлёт такие запросы потоком: журнал получает одну
	// запись на окно по маршруту, метрика — каждый отказ (П3-13).
	s.metrics.ProtocolV5Rejected()
	s.repeats.Log(r.Context(), log, slog.LevelWarn, "v5/"+sp.name, "отклонён запрос протокола v5",
		slog.String("route", sp.name), slog.String("client", clientKey(client)), slog.String("marker", marker))
	writeCode(w, protocol.CodeProtocolV5NotSupported)
	return true
}

// failRequest — fail для отказа обработчика. Тело без объявленной длины
// отсекается при чтении, и у диагностического запроса этот 413 уходит без
// записи в журнал (FR-53) так же, как отказ по объявленной длине в
// checkPayload: у оригинала обе ветки — один processBody с одной проверкой
// testKey (routing.js:302-318).
func (s *Server) failRequest(w http.ResponseWriter, r *http.Request, tn *tenant.Tenant, log *slog.Logger, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) && diagnostic(r, tn) {
		writeText(w, http.StatusRequestEntityTooLarge, "")
		return
	}
	s.fail(w, log, err)
}

// fail — точка отображения ошибки в ответ HTTP (NFR-12): обработчики
// возвращают ошибку, а не решают, каким кодом на неё отвечать.
func (s *Server) fail(w http.ResponseWriter, log *slog.Logger, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		// Тело переросло предел уже при чтении: кода 40xx у этого отказа нет —
		// он транспортный (FR-20). У WebSocket аналога нет: там предел кадра
		// стережёт сама библиотека и закрывает соединение кодом 1009.
		log.Warn("тело запроса больше предела", slog.Int64("limit", tooLarge.Limit))
		writeText(w, http.StatusRequestEntityTooLarge, "")
		return
	}
	if errors.Is(err, errBodyTimeout) {
		// Тело не дочитано в срок (П3-07): отказ транспортный, как и 413, —
		// кода 40xx у него нет. Соединение закрывается: недочитанный хвост
		// сбил бы разбор следующего запроса на том же keep-alive.
		log.Warn("тело запроса не дочитано в отведённый срок", slog.Any("error", err))
		w.Header().Set(headerConnection, "close")
		writeText(w, http.StatusRequestTimeout, "")
		return
	}
	writeCode(w, failCode(log, err))
}

// failCode — единственная точка отображения ошибки в прикладной код (NFR-12):
// и статус HTTP, и код кадра закрытия WebSocket берутся отсюда, а не собираются
// на каждом маршруте заново.
func failCode(log *slog.Logger, err error) protocol.Code {
	if code, ok := protocol.CodeOf(err); ok {
		log.Debug("запрос отклонён", slog.Int("code", int(code)), slog.Any("error", err))
		return code
	}
	// Кода нет — значит это отказ сервера, а не запроса. Молчать о нём нельзя
	// (NFR-13), а придумывать тело сверх таблицы контракта — тем более: 500
	// уходит с пустым телом по тому же правилу, по которому его отдаёт
	// getStatusText оригинала при неизвестной причине (FR-25). В кадре закрытия
	// тот же код становится 1000: значения ниже 1000 там недопустимы (FR-18).
	if errors.Is(err, push.ErrNotExecuted) {
		// Отказ исполнения публикации ядро уже записало — одной записью на
		// окно по арендатору (П6-12); смешанный батч /rest/ и кадра WebSocket
		// повторяет его здесь только на debug, как и путь подтверждения
		// приёма (publishFailed, Ф-П1).
		log.Debug("запрос не обслужен", slog.Any("error", err))
		return protocol.Code(http.StatusInternalServerError)
	}
	log.Error("запрос не обслужен", slog.Any("error", err))
	return protocol.Code(http.StatusInternalServerError)
}

// clientKey — адрес источника в виде ключа ограничителя частоты. Неразобранный
// адрес даёт пустой ключ: одна общая корзина честнее, чем строка «invalid IP»,
// притворяющаяся адресом.
func clientKey(addr netip.Addr) string {
	if !addr.IsValid() {
		return ""
	}
	return addr.String()
}
