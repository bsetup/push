package transport

import (
	"net/http"
	"slices"
	"strings"
	"time"
)

// entry — одна запись роутера: методы и префикс пути.
type entry struct {
	methods []string
	path    string
	handler http.Handler
}

// router — маршрутизатор одного слушателя. Стандартный http.ServeMux не годится
// дважды: он сопоставляет по нормализованному пути и выбирает самый длинный
// шаблон, а контракт требует сопоставления по сырому request-target и победы
// первого совпадения по порядку регистрации (site/content/docs/compatibility/routes.md §1.2).
type router struct {
	entries []entry

	// refuse отвечает на неканонический request-target, unparsable — на
	// запрос, которого не разобрал бы Node. Отказы живут у сервера, а не у
	// роутера: им нужны логгер, метрики и доверенные сети для адреса клиента.
	refuse     func(w http.ResponseWriter, r *http.Request, reason string)
	unparsable func(w http.ResponseWriter, r *http.Request, reason, text string)

	// upgrade — путь WebSocket слушателя и его обработчик. Апгрейд — отдельное
	// событие сервера, как server.on("upgrade") у оригинала (server.js:72-90),
	// а не маршрут. Пусто, если маршрута sub на слушателе нет: апгрейдов
	// слушатель не принимает, и запрос с заголовками апгрейда обслуживается
	// как обычный, потому что у оригинала на таком сервере нет обработчика
	// события upgrade.
	upgradePath    string
	upgradeHandler http.Handler
	// handshake отвечает на апгрейд, которому отказала бы библиотека ws.
	handshake func(w http.ResponseWriter, r *http.Request, status int, text string)

	// bodyTimeout — server.read_body_timeout: срок чтения тела ставится
	// всякому запросу с телом до ответа (boundBody).
	bodyTimeout time.Duration

	// known отвечает, называет ли сегмент пути арендатора действующего
	// снимка (tenant.KeyResolver.Known): по нему срезается префикс /<id>/
	// (prefix.go). unknownPrefix сообщает о сегменте, похожем на id, которого
	// в снимке нет, при остатке, нашедшем бы маршрут (ADR-0078).
	known         func(id string) bool
	unknownPrefix func(r *http.Request, segment string)
}

// add регистрирует префиксную запись для перечисленных методов. Метод входит в
// ключ роутера, а не проверяется обработчиком: у оригинала Router.match ищет
// маршрут в this.routes[method], поэтому запрос неподходящим методом не
// совпадает ни с чем и получает обычный 404 (site/content/docs/compatibility/routes.md §1.1).
func (rt *router) add(path string, handler http.Handler, methods ...string) {
	rt.entries = append(rt.entries, entry{methods: methods, path: path, handler: handler})
}

// addUpgrade регистрирует апгрейд WebSocket. Путь у него сравнивается точно:
// GET /bitrix/subws/ с заголовками апгрейда даёт 101, GET /bitrix/subws/x —
// отказ рукопожатия, хотя обычный GET на тот же путь префиксный маршрут
// обслужит (site/content/docs/compatibility/routes.md §1.2, FR-15). Асимметрия оригинала
// воспроизводится.
func (rt *router) addUpgrade(path string, handler http.Handler) {
	rt.upgradePath, rt.upgradeHandler = path, handler
}

func (rt *router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Первым идёт то, что у оригинала отвергал разборщик HTTP до роутера: до
	// маршрутов такой запрос у Node не доходил (parser.go).
	if reason, text := unparsable(r); reason != "" {
		rt.unparsable(w, r, reason, text)
		return
	}
	// Срок тела ставится до любого ответа, и апгрейду тоже: его отказ до 101 —
	// тот же ответ HTTP. В WebSocket срок не переходит: перехват соединения
	// (Hijack) снимает сроки сокета.
	boundBody(w, r, rt.bodyTimeout)
	// Канонический вид проверяется раньше сопоставления: сопоставление идёт по
	// сырому request-target, и путь, который прокси перед сервером
	// нормализует, иначе достался бы не тому маршруту (ADR-0033).
	if reason := nonCanonical(r); reason != "" {
		rt.refuse(w, r, reason)
		return
	}
	// Префикс арендатора срезается после проверки каноничности (она идёт по
	// полному пути) и до апгрейда и маршрутов: дальше запрос виден таким же,
	// как без префикса (ADR-0078).
	r = rt.strip(r)
	if rt.upgradeHandler != nil && nodeUpgrade(r) {
		status, text, subprotocol := handshakeVerdict(r, rt.upgradePath)
		if status != 0 {
			rt.missed(r, rt.upgrades)
			rt.handshake(w, r, status, text)
			return
		}
		rt.upgradeHandler.ServeHTTP(w, withSubprotocol(r, subprotocol))
		return
	}
	for _, e := range rt.entries {
		if e.matches(r) {
			e.handler.ServeHTTP(w, r)
			return
		}
	}
	// Маршрут не найден: 404 с тем же Content-Type и тем же разрешающим
	// заголовком CORS, что у обслуженных запросов (site/content/docs/compatibility/routes.md §1.2).
	rt.missed(r, rt.routes)
	writeText(w, http.StatusNotFound, "")
}

// upgrades — принял бы апгрейд путь WebSocket: сравнение точное, как у
// сторожа рукопожатия.
func (rt *router) upgrades(r *http.Request) bool { return rawPath(r) == rt.upgradePath }

// routes — нашёл бы запрос префиксную запись.
func (rt *router) routes(r *http.Request) bool {
	return slices.ContainsFunc(rt.entries, func(e entry) bool { return e.matches(r) })
}

func (e entry) matches(r *http.Request) bool {
	return e.allows(r.Method) && strings.HasPrefix(target(r), e.path)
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
// request-target вместе с query-строкой (site/content/docs/compatibility/routes.md §1.2). Отсюда и
// сравнение по нему, а не по r.URL.Path: последний уже раскодирован, и запись
// /bitrix/%73ub/ совпала бы с префиксом, которого в запросе не было.
func target(r *http.Request) string {
	if r.RequestURI != "" {
		return r.RequestURI
	}
	return r.URL.RequestURI()
}

// rawPath — часть сырого request-target до query. Точное сравнение WS-пути идёт
// по ней: апгрейд всегда приходит с CHANNEL_ID в query (site/content/docs/compatibility/websocket.md
// §8.1), поэтому сравнить с путём целиком request-target нельзя, а брать
// раскодированный r.URL.Path значит сравнивать в другом представлении, чем
// префиксы.
func rawPath(r *http.Request) string {
	path, _, _ := strings.Cut(target(r), "?")
	return path
}
