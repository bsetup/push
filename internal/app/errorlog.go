package app

import (
	"context"
	"log"
	"log/slog"
	"strings"

	"bsetup-push/internal/logrepeat"
	"bsetup-push/internal/stats"
)

// Журнал ошибок серверов net/http (http.Server.ErrorLog). Пишут в него не
// обработчики, а сама библиотека — о том, что до обработчика не дошло или
// вышло из него аварийно: оборванное TLS-рукопожатие, паника обработчика,
// отказ приёма соединения. Первое приходит потоком: каждый сканер, бросивший
// рукопожатие или постучавший в TLS-слушатель открытым текстом, — запись
// уровня error, и такой поток топил бы настоящие отказы и выбирал предел
// journald. Поэтому записи прореживаются тем же механизмом, что и отказы входа
// клиента (logrepeat), а каждую считает bsetup_push_http_server_errors_total
// (NFR-13, NFR-14).

// serverErrorHeadWords — сколько первых слов записи net/http называют её вид.
// У всех записей сервера net/http они постоянны («http: TLS handshake …»,
// «http: panic serving …», «http: Accept error: …»), а дальше идут адрес
// клиента и подробности, которые ключом прореживания быть не могут.
const serverErrorHeadWords = 3

// serverErrors — журнал ошибок серверов процесса: прореживатель у них общий,
// окно — своё у каждого слушателя и вида записи.
type serverErrors struct {
	log     *slog.Logger
	repeats *logrepeat.Repeats
	metrics *stats.Metrics
}

func newServerErrors(logger *slog.Logger, metrics *stats.Metrics) serverErrors {
	return serverErrors{log: logger, repeats: logrepeat.New(logrepeat.DefaultWindow, nil), metrics: metrics}
}

// errorLog собирает ErrorLog сервера слушателя listener. log.Logger отдаёт
// писателю ровно одну запись на вызов Write и сам упорядочивает вызовы.
func (e serverErrors) errorLog(listener string) *log.Logger {
	return log.New(serverErrorWriter{errors: e, listener: listener}, "", 0)
}

// serverErrorWriter — приёмник записей net/http одного слушателя.
type serverErrorWriter struct {
	errors   serverErrors
	listener string
}

func (w serverErrorWriter) Write(p []byte) (int, error) {
	msg := strings.TrimSuffix(string(p), "\n")
	w.errors.metrics.HTTPServerFailed(serverErrorKind(msg))
	// Контекста у записи нет: её пишет сама библиотека, вне запроса и до него.
	w.errors.repeats.Log(context.Background(), w.errors.log, slog.LevelError,
		w.listener+" "+serverErrorHead(msg), "ошибка HTTP-сервера",
		slog.String("listener", w.listener), slog.String("message", msg))
	return len(p), nil
}

// serverErrorHead — вид записи: её первые serverErrorHeadWords слов.
func serverErrorHead(msg string) string {
	end := 0
	for range serverErrorHeadWords {
		next := strings.IndexByte(msg[end:], ' ')
		if next < 0 {
			return msg
		}
		end += next + 1
	}
	return msg[:end-1]
}

// serverErrorKind — значение метки kind счётчика по началу записи. Незнакомое
// начало — «прочие», а не потерянное событие: тексты принадлежат net/http, и
// новая версия Go вправе завести свои.
func serverErrorKind(msg string) string {
	switch {
	case strings.HasPrefix(msg, "http: TLS handshake error"):
		return stats.ServerErrorTLSHandshake
	case strings.HasPrefix(msg, "http: panic serving"):
		return stats.ServerErrorPanic
	case strings.HasPrefix(msg, "http: Accept error"):
		return stats.ServerErrorAccept
	}
	return stats.ServerErrorOther
}
