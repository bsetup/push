package app

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"bsetup-push/internal/config"
)

// Мягкая остановка процесса по ADR-0007 и FR-47. Порядок шагов — договорённость
// с клиентом, а не деталь реализации:
//
//  1. закрываются слушатели без маршрута pub — новые подписки не принимаются,
//     начатые запросы доживают;
//  2. подписчикам уходит SERVER_RESTART — браузерный клиент планирует
//     переподключение с разбросом, а не принимает разрыв за сетевой сбой;
//  3. пауза shutdown_delay — время на то, чтобы команда дошла; публикации
//     портала в паузе принимаются и доходят до ещё подключённых подписчиков;
//  4. контекст запросов отменяется — WebSocket закрывается кодом 1001,
//     припаркованный long-poll отвечает немедленно, — и закрываются
//     слушатели с маршрутом pub (П4-05);
//  5. процесс ждёт завершения начатых запросов и живых WebSocket-сессий;
//  6. процесс ждёт, пока опустеют конвейеры публикаций: группы, чей ожидающий
//     ушёл раньше исполнения, исполняются без него (ADR-0039), и закрыть
//     драйверы под ними значило бы потерять уже принятые публикации;
//  7. останавливаются фоновые циклы, запись процесса снимается из реестра
//     присутствия (П6-17), закрываются драйверы и база арендаторов.
//
// Все ожидания — в общем сроке shutdown_delay + shutdown_timeout (П4-04):
// зависший драйвер не держит процесс дольше обещанного, а «остановка
// завершена» — последняя запись журнала.

// closeFloor — сколько остановка даёт каждому из последних шагов (фоновым
// циклам, снятию записи процесса, закрытию драйверов), если общий срок уже
// съеден зависшим хранилищем: исправный драйвер закрывается за миллисекунды,
// и бросать его незакрытым из-за чужого зависания незачем. Предел у каждого
// шага свой: общий на три шага съедал бы первый же зависший, и остальные
// получали бы истёкший срок.
const closeFloor = 250 * time.Millisecond

// stopper — остановка процесса со всеми её участниками. Структурой, а не
// позиционными параметрами: порядок шагов и так требует комментария на
// каждый, и путать их местами в вызове было бы слишком легко.
type stopper struct {
	cfg config.Server

	// early закрываются первым шагом, late — вместе с отменой запросов: у
	// них маршрут pub (П4-05).
	early, late []*http.Server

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

	// publications ждёт, пока опустеют конвейеры публикаций и очереди шины
	// арендаторов; не дождавшись, называет чью (Core.Drain).
	publications func(ctx context.Context) error

	// background останавливает фоновые циклы и ждёт их; retire снимает
	// запись процесса из реестра присутствия; shelf — драйверы и база
	// арендаторов. Любое из них может отсутствовать.
	background func()
	retire     func(ctx context.Context) error
	shelf      *shelf

	log *slog.Logger
}

// run ведёт остановку. Общий срок — shutdown_delay плюс shutdown_timeout:
// пауза перед закрытием запланирована, и вычитать её из времени на слив
// начатых запросов было бы подменой обещанного таймаута.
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

	// Пауза выдерживается ради тех, кому предупреждение ушло. Предупреждать
	// было некого — ждать нечего: слушатели подписки уже закрыты, и новым
	// подписчикам взяться неоткуда, а перезапуск простаивающего узла иначе
	// стоил бы shutdown_delay на ровном месте.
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
		// Сессия, не закрывшаяся в отведённый срок, — запись в лог, а не смена
		// кода выхода: остановка остаётся плановой (FR-47).
		s.log.Error("WebSocket-сессии не завершились в отведённый таймаут", slog.Any("error", err))
	}
	if err := s.publications(ctx); err != nil {
		// Срок вышел, а очередь так и не опустела — отказ называет чья. У
		// конвейера публикаций это сообщения: висит хранилище, и принятые
		// публикации теряются целиком. У очереди шины — конверты остальным
		// инстансам: висит шина, локально всё уже записано и разослано.
		// Молчать нельзя ни о том, ни о другом (NFR-13).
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
			s.log.Error("запись процесса не снята из реестра присутствия", slog.Any("error", err))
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
// таймаут слушатель — ошибка в лог, а не смена кода выхода: остановка остаётся
// плановой (FR-47).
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

// later — более поздний из двух моментов.
func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// ignoreHangup перехватывает SIGHUP: действие по умолчанию у него —
// завершение процесса без мягкой остановки, а перечитывания конфигурации у
// процесса нет вовсе (П8-06). Сигнал оставляет запись в журнале — по ней видно,
// что reload ничего не сделал; перезапуск с новой конфигурацией — systemctl
// restart. Возвращённая функция снимает перехват.
func ignoreHangup(log *slog.Logger) func() {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-hup:
				log.Warn("SIGHUP игнорируется: перечитывания конфигурации нет, новая конфигурация — перезапуском")
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(hup)
		close(done)
	}
}
