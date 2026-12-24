package transport

import (
	"context"
	"errors"
	"sync"
)

// ErrShutdown — причина отмены контекста запросов на остановке процесса.
// internal/app отменяет ею общий предок контекстов запросов
// (context.WithCancelCause), и транспорт по причине отличает остановку от
// клиента, бросившего запрос: net/http отменяет контекст и тогда, но без
// причины. Ответ вдогонку остановке нужен клиенту: он уйдёт с курсором.
// Ушедшему клиенту отвечать некому.
var ErrShutdown = errors.New("процесс останавливается")

// shuttingDown отвечает, отменён ли контекст запроса остановкой процесса.
func shuttingDown(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), ErrShutdown)
}

// Участие транспорта в остановке процесса: дождаться живых WebSocket-сессий.
// Всё остальное делает internal/app — закрывает слушатели, рассылает
// SERVER_RESTART через ядро и отменяет контекст запросов (ADR-0007).

// sessions — учёт живых WebSocket-сессий процесса.
//
// sync.WaitGroup здесь не годится: апгрейд поднимает счётчик с нуля из своей
// горутины, а остановка в это же время ждёт, и по контракту WaitGroup это
// гонка, и детектор гонок её показывает. Пара «счётчик под мьютексом плюс
// канал простоя» той же гонки не имеет и умеет ждать с контекстом, чего
// WaitGroup не умеет.
type sessions struct {
	mu    sync.Mutex
	count int
	// idle закрыт, пока сессий нет: ожидание тогда возвращается сразу.
	idle chan struct{}
}

func newSessions() *sessions {
	s := &sessions{idle: make(chan struct{})}
	close(s.idle)
	return s
}

// begin ставит сессию на учёт.
func (s *sessions) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.count == 0 {
		s.idle = make(chan struct{})
	}
	s.count++
}

// end снимает сессию с учёта.
func (s *sessions) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.count--
	if s.count == 0 {
		close(s.idle)
	}
}

// wait ждёт, пока живых сессий не останется, или истечения ctx.
func (s *sessions) wait(ctx context.Context) error {
	s.mu.Lock()
	idle := s.idle
	s.mu.Unlock()

	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WaitSessions ждёт завершения активных WebSocket-сессий или истечения ctx.
//
// Сессии считаются отдельно от запросов, потому что http.Server.Shutdown их не
// видит: апгрейд перехватывает соединение целиком, и http.Server про него
// больше не знает. Вернуться из остановки раньше, чем писатель отправил кадр
// закрытия, значит оборвать связь вместо обещанного 1001
// (site/content/docs/compatibility/websocket.md §10).
func (s *Server) WaitSessions(ctx context.Context) error { return s.sessions.wait(ctx) }
