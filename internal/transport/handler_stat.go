package transport

import (
	"net/http"
)

// handleServerStats — маршрут stat: GET /server-stat/ (FR-40,
// docs/compatibility.md §9.2). Массив записей живых процессов собирает ядро —
// то же тело отдаёт команда serverStats, и второго места, где эта форма
// определена, быть не должно (NFR-12).
//
// Арендатор маршруту не нужен: запись описывает процесс, а не портал, и
// требовать clientId в мультиарендной установке значило бы отвечать 4025 на
// диагностический запрос (свойство маршрута задано в specStat).
func (s *Server) handleServerStats(w http.ResponseWriter, rq *request) error {
	s.counters.Request(commandServerStats)

	// Сбор отменяет уход клиента, но не остановка процесса (workContext).
	ctx, cancel := workContext(rq.http)
	defer cancel()
	resp, err := s.core.ServerStats(ctx)
	if err != nil {
		// Недоступный реестр присутствия — отказ сервера, а не запроса: пустой
		// массив скрыл бы ровно тот случай, ради которого на /server-stat/ и
		// смотрят (NFR-13). Общая точка отображения даст 500 и запись в журнал.
		return err
	}
	return writeResponse(w, rq, resp)
}
