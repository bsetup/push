package transport

import (
	"log/slog"
	"net/http"
)

// Запрос, которого оригинал не получил бы вовсе: его отвергает разборщик HTTP
// самого Node (llhttp) ещё до роутера, ответом «400 Bad Request» с
// Connection: close, без тела, и рвёт соединение (_http_server.js,
// badRequestResponse). net/http терпимее в двух местах, где это видно
// клиенту: метод он принимает в любом регистре и любой, а в request-target
// пропускает байты вне ASCII. Сверено с Node 22: строчный «get», «FOO»,
// методы RTSP и любой байт вне 0x21–0x7E в request-target — 400.

// Значения метки reason у счётчика отказов разборщика — ряда
// bsetup_push_request_unparsable_total{reason} (docs/deployment.md §8.1).
// Строки повторяют константы internal/stats, совпадение держит тест проводки
// в internal/app — как у меток транспорта.
const (
	UnparsableMethod  = "method"
	UnparsableTarget  = "target"
	UnparsableConnect = "connect"
)

// nodeMethods — методы, которые разборщик Node принимает (http.METHODS):
// только в верхнем регистре и только из этого списка. Маршруты используют
// три из них; остальные доходят до роутера и получают его 404, как у
// Router.match оригинала.
var nodeMethods = map[string]bool{
	"ACL": true, "BIND": true, "CHECKOUT": true, "CONNECT": true, "COPY": true, "DELETE": true,
	"GET": true, "HEAD": true, "LINK": true, "LOCK": true, "M-SEARCH": true, "MERGE": true,
	"MKACTIVITY": true, "MKCALENDAR": true, "MKCOL": true, "MOVE": true, "NOTIFY": true,
	"OPTIONS": true, "PATCH": true, "POST": true, "PROPFIND": true, "PROPPATCH": true, "PURGE": true,
	"PUT": true, "QUERY": true, "REBIND": true, "REPORT": true, "SEARCH": true, "SOURCE": true,
	"SUBSCRIBE": true, "TRACE": true, "UNBIND": true, "UNLINK": true, "UNLOCK": true, "UNSUBSCRIBE": true,
}

// unparsable возвращает причину — значение метки reason — и её текст, если
// запрос Node до роутера не довёл бы, или пустые строки. CONNECT разбирается
// Node успешно, но уходит событию connect, а без его обработчика сокет
// закрывается без ответа (_http_server.js, onParserExecuteCommon).
func unparsable(r *http.Request) (reason, text string) {
	if !nodeMethods[r.Method] {
		return UnparsableMethod, "метод вне списка разборщика Node или не в верхнем регистре"
	}
	t := target(r)
	for i := 0; i < len(t); i++ {
		if c := t[i]; c < 0x21 || c > 0x7e {
			return UnparsableTarget, "байт вне видимых символов ASCII в request-target"
		}
	}
	if r.Method == http.MethodConnect {
		return UnparsableConnect, "CONNECT: у Node без обработчика connect соединение закрывается без ответа"
	}
	return "", ""
}

// refuseUnparsable отвечает на запрос, которого Node не разобрал бы, так же,
// как он: 400 без тела, Content-Type и CORS, с закрытием соединения, а на
// CONNECT — закрытием без ответа. Отказ не молчит (NFR-13): счётчик на каждый,
// запись в журнале — одна на окно, сканер шлёт такое потоком (тот же механизм,
// что у неканонического пути).
func (s *Server) refuseUnparsable(w http.ResponseWriter, r *http.Request, reason, text string) {
	s.metrics.RequestUnparsable(reason)

	method, path := r.Method, rawPath(r)
	if len(method) > maxLoggedPath {
		method = method[:maxLoggedPath]
	}
	if len(path) > maxLoggedPath {
		path = path[:maxLoggedPath]
	}
	ctx := WithRequestID(r.Context(), s.log, newRequestID())
	s.repeats.Log(ctx, Logger(ctx), slog.LevelWarn, "parser", "запрос отклонён: разборщик Node его не принял бы",
		slog.String("method", method), slog.String("path", path), slog.String("reason", text),
		slog.String("client", clientText(clientAddr(r, s.trusted))))

	if reason == UnparsableConnect {
		// Перехват не удаётся только там, где соединения нет вовсе (HTTP/2,
		// рекордер тестов): тогда остаётся ближайшее — 400 с закрытием.
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			// Закрытие и есть ответ; его отказ — уже закрытый клиентом сокет.
			_ = conn.Close()
			return
		}
	}
	w.Header().Set(headerConnection, "close")
	w.WriteHeader(http.StatusBadRequest)
}
