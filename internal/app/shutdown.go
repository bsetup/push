package app

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"bsetup-push/internal/config"
)

// Мягкая остановка: SERVER_RESTART, пауза, закрытие WebSocket кодом 1001,
// ожидание начатых запросов (FR-47, ADR-0007). Порядок шагов run виден
// браузерному клиенту: он получает предупреждение и паузу до разрыва,
// планирует переподключение с разбросом и не принимает разрыв за сбой сети.
// Сроки, порядок закрытия слушателей и снятие записи процесса — ADR-0042.
// Драйверы закрываются последними, после опустения конвейеров публикаций
// (Core.Drain).

// closeFloor — сколько остановка даёт каждому из последних шагов (фоновым
// циклам, снятию записи процесса, закрытию драйверов), если общий срок уже
// съеден зависшим хранилищем: исправный драйвер закрывается за миллисекунды,
// и бросать его незакрытым из-за чужого зависания незачем. Предел у каждого
// шага свой: общий на три шага съедал бы первый же зависший, и остальные
// получали бы истёкший срок (ADR-0042, п. 3).
const closeFloor = 250 * time.Millisecond

// stopper — остановка процесса со всеми её участниками. Поля именованные:
// шагов много, и позиционные параметры легко перепутать.
type stopper struct {
	cfg config.Server

	// early закрываются первым шагом, late — вместе с отменой запросов,
	// после паузы: у них маршрут pub, и публикации портала принимаются до
	// конца паузы (startServers).
	early, late []*http.Server

	// restart рассылает SERVER_RESTART и возвращает число доставок. Ожидание
	// ограничено общим сроком остановки: предупреждение идёт конвейером
	// арендатора, и зависшее хранилище не должно держать остановку дольше
	// обещанного.
	restart func(ctx context.Context) int

	// release отменяет контекст запросов: отсюда и 1001 у WebSocket, и
	// немедленный ответ припаркованному опросу.
	release func()

	// sessions ждёт живые WebSocket-сессии: http.Server.Shutdown их не видит —
	// соединение перехвачено апгрейдом.
	sessions func(ctx context.Context) error

	// publications ждёт, пока опустеют конвейеры публикаций и очереди шины
	// арендаторов; не дождавшись, называет чью, а пачки и очереди отправителей
	// в шину сбрасывает с записью до возврата. Драйверы закрываются после
	// него: причина — в Core.Drain.
	publications func(ctx context.Context) error

	// background останавливает фоновые циклы и ждёт их; retire снимает
	// запись процесса из реестра процессов; shelf — драйверы и база
	// арендаторов. Любое из них может отсутствовать.
	background func()
	retire     func(ctx context.Context) error
	shelf      *shelf

	log *slog.Logger
}

// run ведёт остановку и ничего не возвращает: сбой шага остановки — запись в
// журнал, код выхода Run он не меняет, и остановка остаётся плановой (FR-47).
// Все ожидания идут в общем сроке shutdown_delay плюс shutdown_timeout; три
// последних шага (finish) вправе выйти за него на closeFloor каждый. Пауза
// перед закрытием запланирована, и вычитать её из времени на слив начатых
// запросов значило бы подменить обещанный таймаут. «Остановка завершена» —
// последняя запись журнала.
func (s stopper) run() {
	s.log.Info("остановка начата",
		slog.Duration("delay", s.cfg.ShutdownDelay.Duration()),
		slog.Duration("timeout", s.cfg.ShutdownTimeout.Duration()))

	deadline := time.Now().Add(s.cfg.ShutdownDelay.Duration() + s.cfg.ShutdownTimeout.Duration())
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	// Shutdown закрывает слушатели немедленно и дальше ждёт возврата
	// обработчиков — поэтому он запускается до паузы, а дожидаются его после.
	earlyDone := s.drain(ctx, s.early)

	warned := s.restart(ctx)
	s.log.Info("остановка: предупреждение SERVER_RESTART разослано", slog.Int("connections", warned))

	// Пауза нужна тем, кому предупреждение ушло. Если предупреждать было
	// некого, ждать нечего: слушатели подписки уже закрыты, новым подписчикам
	// взяться неоткуда, а перезапуск простаивающего процесса иначе стоил бы
	// shutdown_delay впустую.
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
		// Срок вышел, а очередь не опустела: отказ называет, чья (Core.Drain).
		// Молчать об этом нельзя (NFR-13).
		s.log.Error("публикации не дождались в отведённый таймаут", slog.Any("error", err))
	}

	s.finish(deadline)
	s.log.Info("остановка завершена")
}

// finish — последние шаги остановки: фоновые циклы, запись процесса, драйверы.
// Порядок значим: циклы пользуются драйверами и сами публикуют запись
// процесса, поэтому останавливаются первыми. Срок каждого шага — остаток
// общего, но не меньше closeFloor от начала шага: зависший цикл не отнимает
// срока у снятия записи и у исправных драйверов (ADR-0042). Сверх общего
// срока остановка поэтому выходит не больше чем на три closeFloor.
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
			// Запись не снята — процесс исчезнет из реестра процессов по сроку
			// online_ttl + online_delta, как после kill -9 (FR-40).
			s.log.Error("запись процесса не снята из реестра процессов", slog.Any("error", err))
		}
		cancel()
	}
	ctx, cancel := stepContext(deadline)
	defer cancel()
	s.shelf.close(ctx)
}

// stepContext — срок одного последнего шага остановки: остаток общего, но не
// меньше closeFloor от этого момента.
func stepContext(deadline time.Time) (context.Context, context.CancelFunc) {
	return context.WithDeadline(context.Background(), later(deadline, time.Now().Add(closeFloor)))
}

// drain останавливает слушатели и сообщает о конце каналом. Не уложившийся в
// таймаут слушатель — запись в журнал, остановка остаётся плановой (см.
// stopper.run).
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

// within исполняет f и ждёт её не дольше ctx. Не дождавшись, отвечает false;
// f при этом продолжает своё в собственной горутине — процесс завершается и
// без неё.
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
