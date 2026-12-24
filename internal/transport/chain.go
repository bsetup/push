package transport

import (
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

// Query-параметры, которые разбирает транспорт. Остальные (`hostname`,
// `testKey`, `tag`, `time`, `revision`) принимаются и игнорируются, как и у
// оригинала (site/content/docs/compatibility/requests.md §2.1).
const (
	paramChannelID  = "CHANNEL_ID"
	paramClientID   = "clientId"
	paramMessageID  = "mid"
	paramBinaryMode = "binaryMode"
	paramToken      = "token"
	paramJSONRPC    = "jsonRpc"
	paramSignature  = "signature"
)

// binaryMode сообщает, что запрос идёт в режиме protobuf. Сравнение строгое:
// «True», «1» и любое другое значение равносильны отсутствию параметра. Режим
// определяет только query: Content-Type PHP не выставляет (FR-21,
// site/content/docs/compatibility/routes.md §1.4, site/content/docs/compatibility/requests.md §2.1).
func binaryMode(q url.Values) bool {
	return q.Get(paramBinaryMode) == "true"
}

// spec — свойства маршрута, от которых зависит обвязка запроса. Доверенность
// маршрута (FR-08) задана здесь же: обработчики /pub/ и /rest/ берут её отсюда.
type spec struct {
	name    string
	trust   push.Trust
	class   push.RateClass
	limited bool

	// exposeCursor — ответы маршрута несут Access-Control-Expose-Headers:
	// Last-Message-Id (site/content/docs/compatibility/requests.md §2.3). Только у long-polling:
	// ответ на апгрейд WebSocket его не несёт ни отказом, ни 101.
	exposeCursor bool
}

// request — разобранный запрос: то, что обвязка вычислила один раз для
// обработчика.
type request struct {
	http  *http.Request
	route string

	// query — параметры запроса, разобранные один раз обвязкой. Подписка
	// отпускает их до ожидания (takeSubscription).
	query url.Values

	// binary — режим protobuf (binaryMode), решённый по query один раз.
	binary bool

	// signature — значение query-параметра signature, первое из повторов, как
	// у URLSearchParams.get: подпись публикации облачного режима (ADR-0076),
	// взятая обвязкой один раз. В обычном режиме параметр не значит ничего.
	signature string

	tenant *tenant.Tenant
	client netip.Addr
	log    *slog.Logger
	trust  push.Trust
}

// takeSubscription отдаёт CHANNEL_ID и курсор подписки и отпускает
// разобранный query. Опрос ждёт defaultPollTimeout, WebSocket живёт часами, а
// разобранный query из уникальных пар весит больше десяти длин своей строки
// (ADR-0061), которую на прямом слушателе ограничивает только
// server.max_header_bytes. Саму строку держит net/http, и с ней ничего не
// поделать; держать её разбор незачем.
func (rq *request) takeSubscription() (channels, mid string) {
	channels, mid = rq.query.Get(paramChannelID), rq.query.Get(paramMessageID)
	rq.query = nil
	return channels, mid
}

// handlerFunc — обработчик маршрута. Ошибку он возвращает, а в код её
// отображает failRequest (NFR-12, см. failCode).
type handlerFunc func(w http.ResponseWriter, rq *request) error

// route обвязывает обработчик маршрута общими проверками. Порядок значим и
// выбран так:
//
//  1. request_id — чтобы в логе была видна даже самая ранняя отбраковка (NFR-15);
//  2. CORS-preflight — безусловен: провалившийся preflight закрывает браузеру и
//     сам запрос, поэтому он отвечает раньше любых проверок (FR-19). OPTIONS
//     сюда доходит только на маршруте sub: у остальных его нет в ключе
//     роутера, и он получает 404 (site/content/docs/compatibility/routes.md §1.1);
//  3. арендатор — определяется рано, потому что от него зависит порог
//     max_payload (FR-44); сам отказ определения откладывается, так как 413
//     и 4001 транспортные и обязаны отвечать раньше прикладных кодов
//     арендатора;
//  4. размер тела — 413 до входа в разбор (FR-20, site/content/docs/compatibility/errors.md §5.1);
//  5. признаки протокола v5 — до передачи в ядро (FR-48, ADR-0011);
//  6. отложенный отказ определения арендатора — 4025/4036 (FR-45);
//  7. право публиковать доверенного маршрута — 4026 (FR-59, ADR-0075,
//     ADR-0076): пароль Basic, наличие и формат подписи, у GET — подпись
//     CHANNEL_ID; до частоты, чтобы чужие попытки не тратили корзину
//     арендатора;
//  8. частота запросов — 4029 (FR-36, ADR-0018);
//  9. обработчик; подпись тела облачного режима он сверяет после чтения тела
//     и до разбора — неверный HMAC верного формата корзину уже потратил.
func (s *Server) route(sp spec, h handlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := withRequestID(r.Context(), s.log, newRequestID())
		r = r.WithContext(ctx)

		if r.Method == http.MethodOptions {
			writePreflight(w)
			return
		}
		if sp.exposeCursor {
			// Заголовок есть у всех ответов маршрута, кроме preflight, и у
			// отказов обвязки тоже (site/content/docs/compatibility/requests.md §2.3). Ставится он до
			// проверок: writeCode о маршруте не знает.
			w.Header().Set(headerExposeHeaders, headerLastMessageID)
		}

		q := searchParams(r)
		rq := &request{
			http: r, route: sp.name, query: q, binary: binaryMode(q), signature: q.Get(paramSignature),
			client: clientAddr(r, s.trusted), log: Logger(ctx), trust: sp.trust,
		}

		// Арендатор нужен каждому маршруту: его ключ проверяет подписи
		// (ADR-0012), его пределы действуют (FR-44). Отказ определения отложен
		// до пункта 6 порядка выше. Логин Basic — селектор только доверенного
		// маршрута (ADR-0075, п. 5); пароль остаётся здесь и в запрос не
		// попадает.
		creds := credentials(rq)
		var tenantErr error
		rq.tenant, tenantErr = s.tenants.Resolve(ctx, tenant.Selector{
			Prefix:   tenantPrefix(r),
			ClientID: rq.query.Get(paramClientID),
			Host:     r.Host,
			User:     creds.User,
		})

		if !s.checkPayload(w, rq) {
			return
		}
		if s.rejectProtocolV5(w, rq, sp) {
			return
		}
		if tenantErr != nil {
			// Отказ определения арендатора считается здесь, а не в failCode:
			// тот отображает любой отказ и ничего не считает, а тревога
			// поднимается на рассинхроне Host/clientId портала (FR-45, NFR-16).
			if code, ok := protocol.CodeOf(tenantErr); ok {
				s.metrics.TenantRejected(int(code))
				s.tenantRefused(rq, code, tenantErr)
			}
			writeCode(w, failCode(rq.log, tenantErr))
			return
		}
		if s.refusePublisher(w, rq, sp, creds) {
			return
		}
		if sp.limited {
			if err := s.core.Allow(rq.tenant, sp.class, clientKey(rq.client)); err != nil {
				s.rateLimited(rq, sp, err)
				writeCode(w, failCode(rq.log, err))
				return
			}
		}

		if err := h(w, rq); err != nil {
			s.failRequest(w, rq, err)
		}
	})
}

// checkPayload отбраковывает слишком большое тело до любого разбора (FR-20).
// Объявленная длина проверяется здесь, а тело сверх предела без объявленной
// длины (Transfer-Encoding: chunked) отсекает http.MaxBytesReader при чтении:
// его ошибка доезжает до failRequest и превращается в тот же 413. В обоих
// случаях ответ уходит, когда прочитан limit+1 байт тела, как у оригинала: тот
// копит тело до превышения предела и лишь тогда отвечает 413 и рвёт соединение
// (routing.js:302-318). Ответ по одной объявленной длине клиент, пишущий тело
// целиком до чтения ответа, получал бы обрывом записи вместо 413.
func (s *Server) checkPayload(w http.ResponseWriter, rq *request) bool {
	r := rq.http
	limit := int64(s.core.MaxPayload(rq.tenant))
	if r.ContentLength > limit {
		// Соединение закрывается: хвост тела сверх limit+1 байт мы не читаем, а
		// оставшись в сокете, он сбил бы разбор следующего запроса на том же
		// keep-alive (site/content/docs/compatibility/errors.md §5.1).
		w.Header().Set(headerConnection, "close")
		s.drain(w, r, limit+1)
		s.bodyRefused(rq, InputBodyTooLarge, msgBodyTooLarge,
			slog.Int64("bytes", r.ContentLength), slog.Int64("limit", limit))
		writeText(w, http.StatusRequestEntityTooLarge, "")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	return true
}

// diagnostic отвечает, предъявил ли запрос диагностический ключ: подписан ли им
// CHANNEL_ID (FR-53, site/content/docs/configuration/params.md). Единственный эффект пометки —
// подавление записи в журнал об отказе по размеру тела, поэтому её
// спрашивают только на этом пути: проверки доступности не должны засорять
// журнал, а сам отказ остаётся отказом.
//
// Оригинал сверял query-параметр testKey с debug.testConnectionKey
// (routing.js:313-316); у нас пометку даёт подпись CHANNEL_ID, а параметр
// testKey принимается и игнорируется (site/content/docs/compatibility/requests.md §2.1, ADR-0028).
func diagnostic(rq *request) bool {
	if rq.tenant == nil {
		return false
	}
	return rq.tenant.Verifier().Diagnostic(rq.query.Get(paramChannelID))
}

// rejectProtocolV5 отвергает запрос с признаками пятой версии протокола
// (ADR-0011). Проверка едина для всех маршрутов и обоих транспортов и стоит до
// передачи в ядро; тихая обработка такого запроса как v4 маскировала бы
// рассинхрон настройки портала.
func (s *Server) rejectProtocolV5(w http.ResponseWriter, rq *request, sp spec) bool {
	q := rq.query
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
	// запись на окно по маршруту, метрика — каждый отказ.
	s.metrics.ProtocolV5Rejected()
	s.repeats.Log(rq.http.Context(), rq.log, slog.LevelWarn, "v5/"+sp.name, "отклонён запрос протокола v5",
		slog.String("route", sp.name), slog.String("client", clientText(rq.client)), slog.String("marker", marker))
	writeCode(w, protocol.CodeProtocolV5NotSupported)
	return true
}
