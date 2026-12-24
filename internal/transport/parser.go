package transport

import (
	"log/slog"
	"net/http"
)

const (
	UnparsableMethod  = "method"
	UnparsableTarget  = "target"
	UnparsableConnect = "connect"
)

var nodeMethods = map[string]bool{
	"ACL": true, "BIND": true, "CHECKOUT": true, "CONNECT": true, "COPY": true, "DELETE": true,
	"GET": true, "HEAD": true, "LINK": true, "LOCK": true, "M-SEARCH": true, "MERGE": true,
	"MKACTIVITY": true, "MKCALENDAR": true, "MKCOL": true, "MOVE": true, "NOTIFY": true,
	"OPTIONS": true, "PATCH": true, "POST": true, "PROPFIND": true, "PROPPATCH": true, "PURGE": true,
	"PUT": true, "QUERY": true, "REBIND": true, "REPORT": true, "SEARCH": true, "SOURCE": true,
	"SUBSCRIBE": true, "TRACE": true, "UNBIND": true, "UNLINK": true, "UNLOCK": true, "UNSUBSCRIBE": true,
}

func unparsable(r *http.Request) (reason, text string) {
	if !nodeMethods[r.Method] {
		return UnparsableMethod, "метод вне списка разборщика Node или не в верхнем регистре"
	}
	t := target(r)
	for i := range len(t) {
		if c := t[i]; c < 0x21 || c > 0x7e {
			return UnparsableTarget, "байт вне видимых символов ASCII в request-target"
		}
	}
	if r.Method == http.MethodConnect {
		return UnparsableConnect, "CONNECT: у Node без обработчика connect соединение закрывается без ответа"
	}
	return "", ""
}

func (s *Server) refuseUnparsable(w http.ResponseWriter, r *http.Request, reason, text string) {
	s.metrics.RequestUnparsable(reason)

	method := r.Method
	if len(method) > maxLoggedPath {
		method = method[:maxLoggedPath]
	}
	ctx := withRequestID(r.Context(), s.log, newRequestID())
	s.repeats.Log(ctx, Logger(ctx), slog.LevelWarn, "parser", "запрос отклонён: разборщик Node его не принял бы",
		slog.String("method", method), slog.String("path", loggedPath(r)), slog.String("reason", text),
		slog.String("client", clientText(clientAddr(r, s.trusted))))

	if reason == UnparsableConnect {
		// Если Hijack недоступен, например в HTTP/2, остаётся ответ 400.
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			// Закрытие и есть ответ; его отказ — уже закрытый клиентом сокет.
			_ = conn.Close()
			return
		}
	}
	w.Header().Set(headerConnection, "close")
	w.WriteHeader(http.StatusBadRequest)
}
