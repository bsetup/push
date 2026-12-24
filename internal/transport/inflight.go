package transport

import (
	"context"
	"net/http"
)

// workContext не отменяет начатый запрос остановкой (ADR-0007).
// После остановки net/http уже не сообщит отдельно об уходе клиента.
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
