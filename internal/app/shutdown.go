package app

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"bsetup-push/internal/config"
)

const closeFloor = 250 * time.Millisecond

type stopper struct {
	cfg config.Server

	early, late []*http.Server

	restart func(ctx context.Context) int

	release func()

	// http.Server.Shutdown не ждёт перехваченные WebSocket-соединения.
	sessions func(ctx context.Context) error

	publications func(ctx context.Context) error

	background func()
	retire     func(ctx context.Context) error
	shelf      *shelf

	log *slog.Logger
}

// Запланированная пауза не вычитается из срока слива запросов.
// Сбой шага записывается в журнал и не меняет код плановой остановки.
func (s stopper) run() {
	s.log.Info("остановка начата",
		slog.Duration("delay", s.cfg.ShutdownDelay.Duration()),
		slog.Duration("timeout", s.cfg.ShutdownTimeout.Duration()))

	deadline := time.Now().Add(s.cfg.ShutdownDelay.Duration() + s.cfg.ShutdownTimeout.Duration())
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	// Shutdown закрывает слушатели сразу, а обработчики ждутся после паузы.
	earlyDone := s.drain(ctx, s.early)

	warned := s.restart(ctx)
	s.log.Info("остановка: предупреждение SERVER_RESTART разослано", slog.Int("connections", warned))

	// Без предупреждённых соединений пауза не нужна.
	if warned > 0 {
		select {
		case <-time.After(s.cfg.ShutdownDelay.Duration()):
		case <-ctx.Done():
		}
	}

	s.log.Info("остановка: соединения закрываются")
	s.release()
	lateDone := s.drain(ctx, s.late)
	<-earlyDone
	<-lateDone

	if err := s.sessions(ctx); err != nil {
		s.log.Error("WebSocket-сессии не завершились в отведённый таймаут", slog.Any("error", err))
	}
	if err := s.publications(ctx); err != nil {
		s.log.Error("публикации не дождались в отведённый таймаут", slog.Any("error", err))
	}

	s.finish(deadline)
	s.log.Info("остановка завершена")
}

// Циклы останавливаются до снятия записи и закрытия используемых драйверов.
func (s stopper) finish(deadline time.Time) {
	if s.background != nil {
		ctx, cancel := stepContext(deadline)
		if !within(ctx, s.background) {
			s.log.Error("фоновые циклы не остановились в отведённый таймаут: драйвер не отвечает")
		}
		cancel()
	}
	if s.retire != nil {
		ctx, cancel := stepContext(deadline)
		if err := s.retire(ctx); err != nil {
			s.log.Error("запись процесса не снята из реестра процессов", slog.Any("error", err))
		}
		cancel()
	}
	ctx, cancel := stepContext(deadline)
	defer cancel()
	s.shelf.close(ctx)
}

func stepContext(deadline time.Time) (context.Context, context.CancelFunc) {
	return context.WithDeadline(context.Background(), later(deadline, time.Now().Add(closeFloor)))
}

func (s stopper) drain(ctx context.Context, servers []*http.Server) <-chan struct{} {
	done := make(chan struct{})
	var wg sync.WaitGroup
	for _, srv := range servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := srv.Shutdown(ctx); err != nil {
				s.log.Error("слушатель не остановился в отведённый таймаут", slog.Any("error", err))
			}
		}()
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	return done
}

// По истечении ctx функция продолжает работать в своей горутине.
func within(ctx context.Context, f func()) bool {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
