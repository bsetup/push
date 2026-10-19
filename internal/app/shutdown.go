package app

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"bsetup-push/internal/config"
)

// Мягкая остановка процесса по ADR-0007 и FR-47. Порядок шагов — договорённость
// с клиентом, а не деталь реализации:
//
//  1. слушатели закрываются — новые запросы не принимаются, начатые доживают;
//  2. подписчикам уходит SERVER_RESTART — браузерный клиент планирует
//     переподключение с разбросом, а не принимает разрыв за сетевой сбой;
//  3. пауза shutdown_delay — время на то, чтобы команда дошла;
//  4. контекст запросов отменяется — WebSocket закрывается кодом 1001,
//     припаркованный long-poll отвечает немедленно;
//  5. процесс ждёт завершения начатых запросов и живых WebSocket-сессий;
//  6. процесс ждёт, пока опустеют конвейеры публикаций: группы, чей ожидающий
//     ушёл раньше исполнения, исполняются без него (ADR-0039), и закрыть
//     драйверы под ними значило бы потерять уже принятые публикации.
//
// Шаг 1 идёт первым, а не последним: пока держится пауза, узел уже не должен
// принимать новые подписки — они всё равно оборвались бы через мгновение.

// stopper — остановка процесса со всеми её участниками. Структурой, а не
// шестью позиционными параметрами: порядок шагов и так требует комментария на
// каждый, и путать их местами в вызове было бы слишком легко.
type stopper struct {
	cfg     config.Server
	servers []*http.Server

	// restart рассылает SERVER_RESTART и возвращает число доставок. Срок —
	// общий срок остановки: предупреждение идёт конвейером арендатора, и
	// зависшее хранилище не должно держать остановку дольше обещанного.
	restart func(ctx context.Context) int

	// release отменяет контекст запросов: отсюда и 1001 у WebSocket, и
	// немедленный ответ припаркованному опросу.
	release func()

	// sessions ждёт живые WebSocket-сессии: http.Server.Shutdown их не видит —
	// соединение перехвачено апгрейдом.
	sessions func(ctx context.Context) error

	// publications ждёт, пока опустеют конвейеры публикаций арендаторов.
	publications func(ctx context.Context) error

	log *slog.Logger
}

// run ведёт остановку. Общий срок — shutdown_delay плюс shutdown_timeout:
// пауза перед закрытием запланирована, и вычитать её из времени на слив
// начатых запросов было бы подменой обещанного таймаута.
func (s stopper) run() {
	s.log.Info("остановка начата",
		slog.Duration("delay", s.cfg.ShutdownDelay.Duration()),
		slog.Duration("timeout", s.cfg.ShutdownTimeout.Duration()))

	ctx, cancel := context.WithTimeout(context.Background(),
		s.cfg.ShutdownDelay.Duration()+s.cfg.ShutdownTimeout.Duration())
	defer cancel()

	// Shutdown закрывает слушатели немедленно и дальше ждёт возврата
	// обработчиков — поэтому он запускается до паузы, а дожидаются его после.
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		s.drain(ctx)
	}()

	warned := s.restart(ctx)
	s.log.Info("остановка: предупреждение SERVER_RESTART разослано", slog.Int("connections", warned))

	// Пауза выдерживается ради тех, кому предупреждение ушло. Предупреждать
	// было некого — ждать нечего: слушатели уже закрыты, и новым подписчикам
	// взяться неоткуда, а перезапуск простаивающего узла иначе стоил бы
	// shutdown_delay на ровном месте.
	if warned > 0 {
		select {
		case <-time.After(s.cfg.ShutdownDelay.Duration()):
		case <-ctx.Done():
		}
	}

	s.log.Info("остановка: соединения закрываются")
	s.release()
	<-drained

	if err := s.sessions(ctx); err != nil {
		// Сессия, не закрывшаяся в отведённый срок, — запись в лог, а не смена
		// кода выхода: остановка остаётся плановой (FR-47).
		s.log.Error("WebSocket-сессии не завершились в отведённый таймаут", slog.Any("error", err))
	}
	if err := s.publications(ctx); err != nil {
		// Срок вышел, а хранилище так и не ответило: принятые публикации,
		// оставшиеся в очереди, теряются — молчать об этом нельзя (NFR-13).
		s.log.Error("конвейеры публикаций не опустели в отведённый таймаут", slog.Any("error", err))
	}
	s.log.Info("остановка завершена")
}

// drain останавливает все слушатели. Не уложившийся в таймаут слушатель —
// ошибка в лог, а не смена кода выхода: остановка остаётся плановой (FR-47).
func (s stopper) drain(ctx context.Context) {
	var wg sync.WaitGroup
	for _, srv := range s.servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := srv.Shutdown(ctx); err != nil {
				s.log.Error("слушатель не остановился в отведённый таймаут", slog.Any("error", err))
			}
		}()
	}
	wg.Wait()
}
