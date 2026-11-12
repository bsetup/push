package transport

import (
	"context"
	"net/http"
)

// workContext — контекст работы короткого запроса: статистики каналов и
// процессов, батча с ответом. Уход клиента его отменяет, как и контекст
// запроса: отвечать становится некому. Остановка процесса — нет. Отмена
// контекста запросов на остановке будит припаркованный опрос и закрывает
// WebSocket (ADR-0007), а слушатель публикации закрывается только после неё,
// и запрос портала, начатый в паузе, она застаёт посреди чтения. Такой запрос
// остановка дожидается, и ответ ему нужен настоящий, а не «все не в сети»,
// отказ или пустой 200. Срок этой работы — сроки операций портов и
// server.shutdown_timeout.
//
// Клиент, ушедший уже после остановки, работу не отменяет: контекст запроса
// к тому времени отменён, и второго сигнала у net/http нет.
func workContext(r *http.Request) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(r.Context()))
	stop := context.AfterFunc(r.Context(), func() {
		if !shuttingDown(r.Context()) {
			cancel(context.Cause(r.Context()))
		}
	})
	return ctx, func() {
		stop()
		cancel(nil)
	}
}
