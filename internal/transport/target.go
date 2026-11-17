package transport

import (
	"log/slog"
	"net/http"
	"strings"

	"bsetup-push/internal/config"
)

// maxLoggedPath — сколько байт пути попадает в запись об отказе. Путь
// присылает клиент, и сканер, перебирающий обходы, иначе писал бы в журнал
// столько, сколько позволяет max_header_bytes.
const maxLoggedPath = 256

// withoutUserinfo — путь запроса без userinfo для записи об отказе (NFR-22).
// Absolute-form и authority-form («http://portal-a:<секрет>@127.0.0.1:890/…»)
// несут в userinfo Basic-секрет: такой запрос отвергается до маршрута, но путь
// в записи об отказе повторил бы секрет. Userinfo ищется только в авторитете —
// от начала (после «://», если до него нет ни «:», ни «/», ни «@», — это схема,
// она остаётся) до первого «/», — и срезается до последнего «@» в нём, как
// делит авторитет url.Parse; «@» в пути после авторитета — часть пути. В
// логине (id арендатора) и секрете публикации «/» не бывает, так что
// настоящий секрет авторитет не покидает. У пути с «/» в начале (origin-form)
// userinfo не бывает, и он остаётся как есть.
func withoutUserinfo(path string) string {
	if strings.HasPrefix(path, "/") {
		return path
	}
	scheme, rest := "", path
	if before, after, ok := strings.Cut(path, "://"); ok && !strings.ContainsAny(before, ":/@") {
		scheme, rest = before+"://", after
	}
	authority, tail := rest, ""
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		authority, tail = rest[:slash], rest[slash:]
	}
	at := strings.LastIndexByte(authority, '@')
	if at < 0 {
		return path
	}
	return scheme + authority[at+1:] + tail
}

// nonCanonical возвращает причину, по которой request-target не принимается,
// или пустую строку. Проверяется только часть до первого «?»: в query законно
// бывают «%2F» и «%3A» от encodeURIComponent клиента pull.js и «/» в
// CHANNEL_ID от PHP (ADR-0033).
//
// Форма запроса обязана быть origin-form — путь с «/» в начале: это правило
// входит в CheckPath. Absolute-form («http://host/путь») и authority-form
// префикс маршрута не совпадут никогда, а прокси прочтёт их как путь;
// единственное исключение — «OPTIONS *»: у него маршрута нет, и он получает
// обычный 404.
func nonCanonical(r *http.Request) string {
	if r.Method == http.MethodOptions && target(r) == "*" {
		return ""
	}
	if err := config.CheckPath(rawPath(r)); err != nil {
		return err.Error()
	}
	return ""
}

// refuseTarget отвечает на неканонический request-target. Отказ транспортный,
// как 413: кода 40xx у него нет, тело пустое, Content-Type и CORS — как у
// обычного ответа, иначе браузер увидел бы немую сетевую ошибку. WebSocket-
// апгрейд получает сырой 400 — ответ, которым библиотека ws оригинала
// отказывает апгрейду мимо своего пути (abortHandshake): у оригинала путь
// WebSocket сравнивается точно, и неканонический путь с ним не совпадает
// никогда (docs/compatibility.md §1.2).
func (s *Server) refuseTarget(w http.ResponseWriter, r *http.Request, reason string) {
	s.metrics.TargetRejected()

	// Сканер перебирает обходы потоком: журнал получает одну запись на окно,
	// метрика выше — каждый отказ (тот же механизм, что у протокола v5).
	ctx := withRequestID(r.Context(), s.log, newRequestID())
	s.repeats.Log(ctx, Logger(ctx), slog.LevelWarn, "target", "неканонический путь запроса отклонён",
		slog.String("method", r.Method), slog.String("path", loggedPath(r)), slog.String("reason", reason),
		slog.String("client", clientText(clientAddr(r, s.trusted))))

	if isWebSocketUpgrade(r) {
		writeHandshakeRefusal(w, http.StatusBadRequest, http.StatusText(http.StatusBadRequest))
		return
	}
	writeText(w, http.StatusBadRequest, "")
}

// refuseHandshake отвечает на апгрейд, которому отказала бы библиотека ws
// оригинала (handshakeVerdict). Отказ виден эксплуатанту счётчиком отказов
// WebSocket на стадии upgrade и записью в журнале; клиент, стучащийся не туда,
// стучится потоком, поэтому запись прореживается.
func (s *Server) refuseHandshake(w http.ResponseWriter, r *http.Request, status int, text string) {
	s.metrics.WebSocketFailed(wsOpUpgrade)

	ctx := withRequestID(r.Context(), s.log, newRequestID())
	s.repeats.Log(ctx, Logger(ctx), slog.LevelWarn, "handshake", "апгрейд WebSocket отклонён",
		slog.String("method", r.Method), slog.String("path", loggedPath(r)), slog.String("reason", text),
		slog.String("client", clientText(clientAddr(r, s.trusted))))

	writeHandshakeRefusal(w, status, text)
}

// writeHandshakeRefusal — отказ рукопожатия WebSocket тем же ответом, что
// abortHandshake библиотеки ws 8: статус, Connection: close, text/html и текст
// отказа телом — его название статуса или сообщение ws, а у отказа по версии
// ещё Sec-WebSocket-Version с версиями, которые ws принимает; net/http
// добавляет от себя только Date. Закрытие соединения обязательно: клиент
// апгрейда не ждёт на нём следующего запроса.
func writeHandshakeRefusal(w http.ResponseWriter, status int, text string) {
	h := w.Header()
	h.Set(headerConnection, "close")
	h.Set(headerContentType, "text/html")
	if text == wsVersionRefusal {
		h.Set("Sec-WebSocket-Version", wsVersions)
	}
	w.WriteHeader(status)
	// Отказ записи — ушедший клиент: соединение закрывается и так.
	_, _ = w.Write([]byte(text))
}
