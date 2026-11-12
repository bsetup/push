package app

import (
	"log/slog"
	"net/http"
	"net/http/pprof"

	"bsetup-push/internal/config"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/transport"
)

// pathPprof — префикс профилировщика. Он же зашит в самих обработчиках
// net/http/pprof: индекс собирает ссылки от этого пути, и перенести его на
// другой префикс без своей навигации нельзя.
const pathPprof = "/debug/pprof/"

// registerPprof подключает профилировщик, если он включён конфигурацией. Две
// границы вместо одной (ADR-0015): выключен по умолчанию — от «забыли выключить
// в проде», список сетей — от «включили на время инцидента и не ограничили».
// Дампы кучи и стеков несут содержимое буферов процесса, поэтому второй границы
// не миновать даже во внутренней сети.
func (o *observability) registerPprof(mux *http.ServeMux, cfg config.Observability) error {
	if !cfg.PprofEnabled {
		// Выключенный профилировщик именно отсутствует, а не отвечает отказом:
		// иначе служебный слушатель подтверждал бы наличие поверхности, которой
		// у процесса нет.
		return nil
	}

	// Тот же примитив, что и у security.trusted_proxies: сопоставление сетями,
	// а не подстрокой, и IPv4-в-IPv6 нормализован (ADR-0015, NFR-20).
	allow, err := transport.NewAllowlist(cfg.PprofAllow)
	if err != nil {
		return err
	}

	// Обработчики регистрируются поимённо, а не через pprof.Index на всём
	// префиксе: Index отдаёт по префиксу только те профили, что зарегистрированы
	// в runtime/pprof, а cmdline, profile, symbol и trace у него отдельные.
	profiles := http.NewServeMux()
	profiles.HandleFunc(pathPprof, pprof.Index)
	profiles.HandleFunc(pathPprof+"cmdline", pprof.Cmdline)
	profiles.HandleFunc(pathPprof+"profile", pprof.Profile)
	profiles.HandleFunc(pathPprof+"symbol", pprof.Symbol)
	profiles.HandleFunc(pathPprof+"trace", pprof.Trace)

	mux.Handle(pathPprof, o.allowOnly(allow, profiles))
	return nil
}

// allowOnly пропускает к профилировщику только адреса из списка. Отказ —
// 403: посторонний узнаёт лишь то, что поверхность существует, а эксплуатант,
// пришедший не с той машины, видит разницу между «pprof выключен» (404) и «ваш
// адрес не в списке» (403) — иначе он чинил бы не ту половину конфигурации.
func (o *observability) allowOnly(allow transport.Allowlist, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allow.AllowsPeer(r) {
			// Молчаливого отказа быть не должно (NFR-13): попытка добраться до
			// дампов процесса с постороннего адреса — событие для журнала. Но не
			// запись на запрос: служебный адрес в образе слушает 0.0.0.0, и поток
			// таких запросов выбирал бы предел journald. Первая запись окна
			// называет адрес, счётчик видит каждый отказ (NFR-14).
			o.metrics.ClientInputRejected(stats.InputPprofForbidden)
			o.repeats.Log(r.Context(), o.log, slog.LevelWarn, "pprof", "доступ к pprof запрещён",
				slog.String("peer", r.RemoteAddr), slog.String("path", r.URL.Path))
			writePlain(w, http.StatusForbidden, "forbidden\n")
			return
		}
		next.ServeHTTP(w, r)
	})
}
