package push

import (
	"context"
	"fmt"
	"log/slog"
)

// Приём с межинстансной шины: рассылка чужих конвертов локальным соединениям
// и реакция на разрыв подписки (ADR-0044).

// Consume принимает конверты с шины и рассылает их локальным соединениям.
// Возвращается по отмене контекста или закрытию потока — и то и другое штатно.
func (c *Core) Consume(ctx context.Context) error {
	stream, err := c.bus.Subscribe(ctx)
	if err != nil {
		c.metrics.DriverFailed(DriverBus, busOpSubscribe)
		return fmt.Errorf("подписка на шину: %w", err)
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case env, ok := <-stream:
			if !ok {
				return nil
			}
			if env.Resync {
				c.resync(ctx)
				continue
			}
			if env.Origin == c.origin {
				// Собственная публикация: локальным соединениям она уже
				// доставлена при публикации, и второй раз ушла бы тем же
				// сокетам (FR-38).
				continue
			}
			c.metrics.Delivered(env.Tenant, c.hub.Broadcast(env.Tenant, env.Rcpt, env.Message))
		}
	}
}

// resync снимает локальные соединения после восстановления подписки на шину,
// если за разрыв было что пропустить: конверты других инстансов,
// опубликованные за разрыв, сюда не пришли. Клиент WebSocket получает кадр
// закрытия 1012, припаркованный опрос — ответ 304 со своим курсором;
// переподключившись, оба докачивают пропущенное из хранилища (П4-07,
// ADR-0044).
//
// Признак другого инстанса — живая запись в реестре процессов с чужим uid.
// Её нет — процесс в кластере один (режим single: шина redis при одном
// инстансе), пропускать было нечего, и соединения остаются. Реестр не
// прочитан — признаков одиночества нет, и соединения снимаются: лишняя
// докачка дешевле молча потерянных конвертов.
func (c *Core) resync(ctx context.Context) {
	others, err := c.otherInstances(ctx)
	if err == nil && others == 0 {
		c.log.Info("подписка на шину восстановлена после разрыва; других инстансов в реестре процессов нет — " +
			"пропущенных конвертов нет, соединения не закрываются")
		return
	}
	attrs := []slog.Attr{slog.Int("connections", c.hub.Resync())}
	if err != nil {
		attrs = append(attrs, slog.String("reason", "реестр процессов не прочитан"), slog.Any("error", err))
	} else {
		attrs = append(attrs, slog.Int("instances", others))
	}
	c.log.LogAttrs(ctx, slog.LevelWarn,
		"подписка на шину восстановлена после разрыва: локальные соединения закрыты, клиенты докачают пропущенное", attrs...)
}

// otherInstances — сколько живых процессов, кроме этого, в реестре
// присутствия.
func (c *Core) otherInstances(ctx context.Context) (int, error) {
	procs, err := c.presence.Processes(ctx)
	if err != nil {
		c.metrics.DriverFailed(DriverPresence, presenceOpProcesses)
		return 0, err
	}
	others := 0
	for _, p := range procs {
		if p.UID != c.origin {
			others++
		}
	}
	return others, nil
}
