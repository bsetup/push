package redis

import (
	"errors"
	"log/slog"
)

// allkeys-* допустима у шины ради типового Redis bitrix-env (ADR-0080).

// При скрытой политике её последствия видны как разрывы непрерывности.
func (b *Bus) notePolicy(policy string, err error, fresh bool) error {
	switch {
	case err != nil && !errors.Is(err, errPolicyHidden):
		return err
	case !fresh:
	case errors.Is(err, errPolicyHidden):
		b.log.Info("политика вытеснения Redis шины не проверена: CONFIG GET недоступен; "+
			"при maxmemory-policy allkeys-* каждое вытеснение потока шины — Resync; "+
			"в кластере — переподключение клиентов",
			slog.Any("error", err))
	case evictsAny(policy):
		b.log.Warn("maxmemory-policy Redis шины вытесняет любые ключи, и поток шины тоже: "+
			"каждое вытеснение — Resync; в кластере — переподключение клиентов",
			slog.String("policy", policy),
			slog.String("advice", "noeviction или volatile-*; Redis, общему с кешем портала, — "+
				"отдельный Redis под шину; maxmemory — с запасом на поток: темп публикаций × "+
				"размер конверта × bus.retention (site/content/docs/deployment/redis.md)"))
	}
	return nil
}
