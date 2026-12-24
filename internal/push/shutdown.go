package push

import (
	"context"
	"log/slog"

	"bsetup-push/internal/protocol/pb"
)

// serverRestartBody — тело команды остановки. Собственного формата у неё нет:
// это обычное прикладное сообщение модуля pull, которое браузерный клиент
// разбирает тем же кодом, что и любое другое, а команду узнаёт по полю command
// (pull 26.100, install/js/pull/connector/src/connector.js:335-370;
// site/content/docs/compatibility/websocket.md §10).
//
// Состав params побайтово с портала не снят: это единственное место внешнего
// контракта, описанное структурно (ADR-0007). Клиентский обработчик на params
// не смотрит (`case SystemCommands.SERVER_RESTART: this.reconnect(...)`,
// connector.js:363-367), поэтому объект пустой, а не выдуманный.
const serverRestartBody = `{"module_id":"pull","command":"SERVER_RESTART","params":{}}`

// BroadcastShutdown рассылает всем подписанным соединениям процесса команду
// SERVER_RESTART и возвращает число доставок (FR-47, ADR-0007). Вызывается
// остановкой процесса до паузы server.shutdown_delay: браузерный клиент по этой
// команде планирует переподключение с разбросом, вместо того чтобы принять
// разрыв за сетевой сбой.
//
// Команда идёт конвейером своего арендатора (ADR-0039): её mid больше всех уже
// разосланных, и всё, что получило mid раньше неё, подписчик получит раньше
// неё. Клиент продолжит докачку с её mid, не перескочив чужое сообщение.
// Ожидание ограничено ctx: зависшее хранилище не должно держать остановку
// дольше её срока.
//
// На шину команда не уходит: каждый инстанс останавливается сам и предупреждает
// собственных подписчиков. Разослать её всему кластеру означало бы объявить
// остановкой всего кластера перезапуск одного узла.
func (c *Core) BroadcastShutdown(ctx context.Context) int {
	tenants := c.hub.Tenants()
	groups := make([]*group, 0, len(tenants))
	for _, tn := range tenants {
		g := newGroup([]draft{{
			msg: &pb.OutgoingMessage{
				Body: serverRestartBody,
				// Эфемерна: докачивать предупреждение об остановке после
				// переподключения бессмысленно, оно к тому моменту устарело
				// (FR-28).
				Expiry: 0,
				Sender: &pb.Sender{Type: pb.SenderType_BACKEND},
			},
			restart: true,
		}})
		// Предел очереди к предупреждению не применяется: одно короткое
		// сообщение, и отказать в нём — значит оборвать клиента без
		// предупреждения тогда, когда портал публикует больше всего.
		_ = c.enqueue(tn, g, Trusted, false)
		groups = append(groups, g)
	}

	sent := 0
	for i, g := range groups {
		select {
		case <-g.done:
			sent += g.sent
		case <-ctx.Done():
			c.log.Error("предупреждение об остановке не разослано в отведённый срок",
				slog.Int("tenants", len(groups)-i), slog.Any("error", ctx.Err()))
			return sent
		}
	}
	return sent
}
