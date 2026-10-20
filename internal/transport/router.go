package transport

import (
	"net/http"
	"strings"
)

// entry — одна запись роутера: метод, путь и то, чем путь сопоставляется.
type entry struct {
	methods []string
	path    string
	exact   bool
	handler http.Handler
}

// router — маршрутизатор одного слушателя. Стандартный http.ServeMux не годится
// дважды: он сопоставляет по нормализованному пути и выбирает самый длинный
// шаблон, а контракт требует сопоставления по сырому request-target и победы
// первого совпадения по порядку регистрации (docs/compatibility.md §1.2).
type router struct {
	entries []entry

	// refuse отвечает на неканонический request-target, unparsable — на
	// запрос, которого не разобрал бы Node. Отказы живут у сервера, а не у
	// роутера: им нужны логгер, метрики и доверенные сети для адреса клиента.
	refuse     func(w http.ResponseWriter, r *http.Request, reason string)
	unparsable func(w http.ResponseWriter, r *http.Request, reason string)

	// upgrade — путь WebSocket слушателя. Пусто, если маршрута sub на
	// слушателе нет: тогда апгрейдов он не принимает вовсе, и запрос с
	// заголовками апгрейда обслуживается как обычный — у оригинала на таком
	// сервере нет обработчика события upgrade (server.js:56-99).
	upgrade string
	// handshake отвечает на апгрейд, которому отказала бы библиотека ws.
	handshake func(w http.ResponseWriter, r *http.Request, status int, text string)
}

// add регистрирует префиксную запись для перечисленных методов. Метод входит в
// ключ роутера, а не проверяется обработчиком: у оригинала Router.match ищет
// маршрут в this.routes[method], поэтому запрос неподходящим методом не
// совпадает ни с чем и получает обычный 404 (docs/compatibility.md §1.1).
func (rt *router) add(path string, handler http.Handler, methods ...string) {
	rt.entries = append(rt.entries, entry{methods: methods, path: path, handler: handler})
}

// addUpgrade регистрирует апгрейд WebSocket — запись с точным сравнением пути.
// Такая запись есть ровно одна: у оригинала апгрейд — отдельное событие
// сервера, а не маршрут, поэтому GET /bitrix/subws/ даёт 101, а
// GET /bitrix/subws/x — отказ рукопожатия (docs/compatibility.md §1.2, FR-15).
// Асимметрия с префиксными маршрутами воспроизводится намеренно.
func (rt *router) addUpgrade(path string, handler http.Handler) {
	rt.upgrade = path
	rt.entries = append(rt.entries, entry{methods: []string{http.MethodGet}, path: path, exact: true, handler: handler})
}

func (rt *router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Первым — то, что у оригинала отвергал разборщик HTTP ещё до роутера: до
	// маршрутов такой запрос у Node не доходил вовсе (parser.go).
	if reason := unparsable(r); reason != "" {
		rt.unparsable(w, r, reason)
		return
	}
	// Канонический вид проверяется раньше сопоставления: сопоставление идёт по
	// сырому request-target, и путь, который прокси перед сервером
	// нормализует, иначе достался бы не тому маршруту (ADR-0033).
	if reason := nonCanonical(r); reason != "" {
		rt.refuse(w, r, reason)
		return
	}
	if rt.upgrade != "" && nodeUpgrade(r) {
		if status, text := handshakeVerdict(r, rt.upgrade); status != 0 {
			rt.handshake(w, r, status, text)
			return
		}
	}
	for _, e := range rt.entries {
		if e.matches(r) {
			e.handler.ServeHTTP(w, r)
			return
		}
	}
	// Маршрут не найден — 404 с тем же Content-Type и тем же разрешающим
	// заголовком CORS, что и у обслуженных запросов (§1.2).
	writeText(w, http.StatusNotFound, "")
}

func (e entry) matches(r *http.Request) bool {
	if !e.allows(r.Method) {
		return false
	}
	if e.exact {
		// Точная запись обслуживает только апгрейд: обычный GET на тот же путь
		// уходит дальше, в префиксную запись маршрута sub.
		return isWebSocketUpgrade(r) && rawPath(r) == e.path
	}
	return strings.HasPrefix(target(r), e.path)
}

// allows сравнивает метод точно. Router.match оригинала приводит метод к
// верхнему регистру, но строчный метод до него не доходит: его отвергает
// разборщик HTTP Node, и у нас — сторож разборщика раньше роутера (parser.go).
func (e entry) allows(method string) bool {
	for _, m := range e.methods {
		if m == method {
			return true
		}
	}
	return false
}

// target — то, что оригинал сравнивает с префиксом маршрута: сырой
// request-target вместе с query-строкой (docs/compatibility.md §1.2). Отсюда и
// сравнение по нему, а не по r.URL.Path: последний уже раскодирован, и запись
// /bitrix/%73ub/ совпала бы с префиксом, которого в запросе не было.
func target(r *http.Request) string {
	if r.RequestURI != "" {
		return r.RequestURI
	}
	return r.URL.RequestURI()
}

// rawPath — часть сырого request-target до query. Точное сравнение WS-пути идёт
// по ней: апгрейд всегда приходит с CHANNEL_ID в query (§8.1), поэтому сравнить
// с путём целиком request-target нельзя, а брать раскодированный r.URL.Path —
// значит сравнивать в другом представлении, чем префиксы.
func rawPath(r *http.Request) string {
	path, _, _ := strings.Cut(target(r), "?")
	return path
}

// nodeUpgrade — считает ли запрос апгрейдом разборщик Node (llhttp): заголовок
// Upgrade есть, а среди токенов Connection есть «upgrade». Connection — список
// через запятую, и токен в нём может стоять не первым и после пробела
// («keep-alive, Upgrade»). Протокол в Upgrade тут не важен: его проверяет уже
// библиотека ws.
func nodeUpgrade(r *http.Request) bool {
	if len(r.Header.Values("Upgrade")) == 0 {
		return false
	}
	for _, line := range r.Header.Values(headerConnection) {
		for _, token := range strings.Split(line, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

// isWebSocketUpgrade распознаёт апгрейд именно до WebSocket.
func isWebSocketUpgrade(r *http.Request) bool {
	return nodeUpgrade(r) && strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// handshakeVerdict — отказ, которым ws.Server.handleUpgrade оригинала ответил
// бы на апгрейд (websocket-server.js:241-268), в его порядке: метод, протокол
// в Upgrade, путь. Нулевой статус — апгрейд проходит дальше, к библиотеке
// WebSocket. Ключ и версию рукопожатия проверяет уже она.
func handshakeVerdict(r *http.Request, path string) (int, string) {
	switch {
	case r.Method != http.MethodGet:
		return http.StatusMethodNotAllowed, "Invalid HTTP method"
	case !strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
		return http.StatusBadRequest, "Invalid Upgrade header"
	case rawPath(r) != path:
		return http.StatusBadRequest, http.StatusText(http.StatusBadRequest)
	}
	return 0, ""
}
