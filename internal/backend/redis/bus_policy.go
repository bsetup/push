package redis

import (
	"errors"
	"log/slog"
)

// Политика вытеснения Redis шины (ADR-0080, п. 8, решение (г)). Поток шины —
// ключ без срока, и allkeys-* его вытесняет. Порядка это не ломает: позиция
// читателя пропадает, и проверка непрерывности ставит Resync
// (bus_stream.go), — но в кластере каждое вытеснение снимает соединения
// процессов, и клиенты переподключаются волной; одиночный по реестру
// процессов инстанс соединений на Resync не снимает (push/peers.go,
// ADR-0044). Поэтому allkeys-* у шины —
// предупреждение, а не отказ, как у хранилища (store_check.go): у Redis
// bitrix-env политика allkeys-lru, и отказ сломал бы типовую установку.
//
// Политику спрашивает каждое новое соединение обоих клиентов шины —
// публикации и чтения (policyCheck, policy.go): при подписке или, если Redis
// при ней не отвечал, при первой удачной связи (ADR-0035), а за Sentinel — и
// на мастере после переключения (ADR-0081).

// notePolicy — решение шины по политике вытеснения нового соединения
// (policyCheck): запись в журнал о новом ответе Redis, соединение остаётся.
// allkeys-* — запись warn с политикой и советом. Политика, которую Redis не
// отдал (CONFIG запрещён, как в правиле ACL site/content/docs/deployment/redis.md,
// переименован или ответ незнаком — evictionPolicy), — запись info, а не
// warn, как у хранилища: вытеснение
// потока не пройдёт молча — каждое оставит запись warn о недоказанной
// непрерывности (bus_resume.go). Отказ связи — отказ соединению: ответа о
// политике у него нет, и проверка повторится на следующем.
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
