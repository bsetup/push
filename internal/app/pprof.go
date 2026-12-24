package app

import (
	"log/slog"
	"net/http"
	"net/http/pprof"

	"bsetup-push/internal/config"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/transport"
)

// Индекс net/http/pprof строит ссылки с этим фиксированным префиксом.
const pathPprof = "/debug/pprof/"

// Дампы содержат буферы процесса; список сетей обязателен (ADR-0015).
func (o *observability) registerPprof(mux *http.ServeMux, cfg config.Observability) error {
	if !cfg.PprofEnabled {
		return nil
	}

	allow, err := transport.NewAllowlist(cfg.PprofAllow)
	if err != nil {
		return err
	}

	// pprof.Index не обслуживает cmdline, profile, symbol и trace.
	profiles := http.NewServeMux()
	profiles.HandleFunc(pathPprof, pprof.Index)
	profiles.HandleFunc(pathPprof+"cmdline", pprof.Cmdline)
	profiles.HandleFunc(pathPprof+"profile", pprof.Profile)
	profiles.HandleFunc(pathPprof+"symbol", pprof.Symbol)
	profiles.HandleFunc(pathPprof+"trace", pprof.Trace)

	mux.Handle(pathPprof, o.allowOnly(allow, profiles))
	return nil
}

func (o *observability) allowOnly(allow transport.Allowlist, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allow.AllowsPeer(r) {
			// Повторные отказы прореживаются в журнале, но каждый попадает в счётчик.
			o.metrics.ClientInputRejected(stats.InputPprofForbidden)
			o.repeats.Log(r.Context(), o.log, slog.LevelWarn, "pprof", "доступ к pprof запрещён",
				slog.String("peer", r.RemoteAddr), slog.String("path", r.URL.Path))
			writePlain(w, http.StatusForbidden, "forbidden\n")
			return
		}
		next.ServeHTTP(w, r)
	})
}
