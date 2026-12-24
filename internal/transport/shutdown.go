package transport

import (
	"context"
	"errors"
	"sync"
)

var ErrShutdown = errors.New("процесс останавливается")

func shuttingDown(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), ErrShutdown)
}

// WaitGroup не подходит: сессия может начаться с нуля во время ожидания.
// Канал простоя позволяет ждать с контекстом.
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

func (s *sessions) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.count == 0 {
		s.idle = make(chan struct{})
	}
	s.count++
}

func (s *sessions) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.count--
	if s.count == 0 {
		close(s.idle)
	}
}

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

func (s *Server) WaitSessions(ctx context.Context) error { return s.sessions.wait(ctx) }
