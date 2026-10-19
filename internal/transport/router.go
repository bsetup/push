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

	// refuse отвечает на неканонический request-target. Отказ живёт у сервера,
	// а не у роутера: ему нужны логгер, метрики и доверенные сети для адреса
	// клиента.
	refuse func(w http.ResponseWriter, r *http.Request, reason string)
}

// add регистрирует префиксную запись для перечисленных методов. Метод входит в
// ключ роутера, а не проверяется обработчиком: у оригинала Router.match ищет
// маршрут в this.routes[method], поэтому запрос неподходящим методом не
// совпадает ни с чем и получает обычный 404 (docs/compatibility.md §1.1).
func (rt *router) add(path string, handler http.Handler, methods ...string) {
	rt.entries = append(rt.entries, entry{methods: methods, path: path, handler: handler})
}

// addExact регистрирует запись с точным сравнением пути. Такая запись есть
// ровно одна — WebSocket-апгрейд: у оригинала это отдельное событие сервера, а
// не маршрут, поэтому GET /bitrix/subws/ даёт 101, а GET /bitrix/subws/x — нет
// (docs/compatibility.md §1.2, FR-15). Асимметрия воспроизводится намеренно.
func (rt *router) addExact(path string, handler http.Handler, methods ...string) {
	rt.entries = append(rt.entries, entry{methods: methods, path: path, exact: true, handler: handler})
}

func (rt *router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Канонический вид проверяется раньше сопоставления: сопоставление идёт по
	// сырому request-target, и путь, который прокси перед сервером
	// нормализует, иначе достался бы не тому маршруту (ADR-0033).
	if reason := nonCanonical(r); reason != "" {
		rt.refuse(w, r, reason)
		return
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

// allows сравнивает метод без учёта регистра — как method.toUpperCase() у
// оригинала и при регистрации, и при сопоставлении.
func (e entry) allows(method string) bool {
	for _, m := range e.methods {
		if strings.EqualFold(m, method) {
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

// isWebSocketUpgrade распознаёт запрос апгрейда. Заголовок Connection —
// список через запятую, и «upgrade» в нём может стоять не первым.
func isWebSocketUpgrade(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	for _, token := range strings.Split(r.Header.Get(headerConnection), ",") {
		if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
			return true
		}
	}
	return false
}
