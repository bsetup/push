package push

import (
	"context"
	"log/slog"
	"time"

	"bsetup-push/internal/protocol/pb"
)

// serverRestartBody — тело команды остановки. Собственного формата у неё нет:
// это обычное прикладное сообщение модуля pull, которое браузерный клиент
// разбирает тем же кодом, что и любое другое, а команду узнаёт по полю command
// (connector.js:335-370, docs/compatibility.md §10).
//
// Состав params побайтово с портала не снят — это единственное место внешнего
// контракта, описанное структурно (ADR-0007). Клиентский обработчик на params
// не смотрит вовсе: `case SystemCommands.SERVER_RESTART: this.reconnect(...)`,
// — поэтому объект пустой, а не выдуманный.
const serverRestartBody = `{"module_id":"pull","command":"SERVER_RESTART","params":{}}`

// BroadcastShutdown рассылает всем подписанным соединениям процесса команду
// SERVER_RESTART и возвращает число доставок (FR-47, ADR-0007). Вызывается
// остановкой процесса до паузы shutdown_delay: браузерный клиент по этой
// команде планирует переподключение с разбросом, вместо того чтобы принять
// разрыв за сетевой сбой.
//
// На шину команда не уходит: каждый инстанс останавливается сам и предупреждает
// собственных подписчиков. Разослать её всему кластеру означало бы объявить
// остановкой всего кластера перезапуск одного узла.
func (c *Core) BroadcastShutdown(ctx context.Context) int {
	return c.hub.BroadcastAll(func(tenant string) *pb.OutgoingMessage {
		start := time.Now()
		id, err := c.store.NextID(ctx, tenant)
		c.observeStore(StoreOpNextID, start, err)
		if err != nil {
			// Без mid команду отправлять нечем: клиент запомнил бы выдуманное
			// значение курсором сессии и продолжил бы им докачку (ADR-0002).
			// Молчать об этом нельзя (NFR-13).
			c.log.Error("предупреждение об остановке не собрано",
				slog.String("tenant", tenant), slog.Any("error", err))
			return nil
		}
		return &pb.OutgoingMessage{
			Id:   id.Bytes(),
			Body: serverRestartBody,
			// Эфемерна намеренно: докачивать предупреждение об остановке после
			// переподключения бессмысленно — оно к тому моменту устарело (FR-28).
			Expiry:  0,
			Created: createdSeconds(id),
			Sender:  &pb.Sender{Type: pb.SenderType_BACKEND},
		}
	})
}
