package transport

import (
	"log/slog"
	"net/http"
)

// notImplemented — строительные леса шага 6, а не часть контракта. Маршруты
// pub, rest и stat регистрируются уже здесь: без этого нельзя ни проверить, что
// слушатель поднимает ровно свой набор маршрутов (FR-46), ни что признаки
// протокола v5 отвергаются на каждом из них (FR-48). Обработчики приходят в
// шагах 7 (pub, текст), 8 (rest и binaryMode), 9 (WebSocket) и 12 (server-stat).
//
// Отвечать 404 нельзя: тогда «маршрут не включён на слушателе» и «маршрут
// включён, но не реализован» стали бы неотличимы, и молчаливо неработающая
// конфигурация выглядела бы опечаткой в пути. Отвечать успехом нельзя тем
// более. Явный 501 с записью в лог — единственный честный ответ до тех шагов.
func (s *Server) notImplemented(route string, step int) handlerFunc {
	return func(w http.ResponseWriter, rq *request) error {
		// Уровень warn, а не error: это ожидаемое состояние промежуточной
		// сборки, и заливать журнал по числу публикаций до шага 7 незачем.
		rq.log.Warn("маршрут ещё не реализован",
			slog.String("route", route), slog.Int("step", step), slog.String("path", rq.http.URL.Path))
		writeText(w, http.StatusNotImplemented, "")
		return nil
	}
}
