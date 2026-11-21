package redis

import (
	"context"
	"errors"
	"log/slog"
)

// Политика вытеснения Redis шины (ADR-0080, п. 8, решение (г)). Поток шины —
// ключ без срока, и allkeys-* его вытесняет. Порядка это не ломает: позиция
// читателя пропадает, и проверка непрерывности ставит Resync
// (bus_stream.go), — но каждое вытеснение снимает соединения процессов, и
// клиенты переподключаются волной. Поэтому allkeys-* у шины —
// предупреждение, а не отказ, как у хранилища (store_check.go): у Redis
// bitrix-env политика allkeys-lru, и отказ сломал бы типовую установку.

// checkPolicy спрашивает политику вытеснения один раз на процесс, после
// удачного якоря: при подписке или, если Redis при ней не отвечал, при первой
// удачной связи (ADR-0035). Вопрос идёт в сроке операции якоря. Отказ связи
// на самом вопросе проверку откладывает до следующего якоря: такая связь
// рвёт и чтение, а о разрыве есть своя запись.
func (t *tail) checkPolicy(ctx context.Context) {
	if t.b.policyChecked.Load() {
		return
	}
	policy, err := evictionPolicy(ctx, t.c)
	if t.b.notePolicy(policy, err) {
		t.b.policyChecked.Store(true)
	}
}

// notePolicy пишет в журнал, чем шине грозит политика вытеснения, и отвечает,
// дал ли Redis ответ. allkeys-* — запись warn с политикой и советом.
// Политика, которую Redis не отдал (CONFIG запрещён, как в правиле ACL
// docs/deployment.md §2.4, или переименован), — запись info, а не warn, как
// у хранилища: вытеснение потока не пройдёт молча — каждое оставит запись
// warn о недоказанной непрерывности (bus_resume.go).
func (b *Bus) notePolicy(policy string, err error) bool {
	switch {
	case errors.Is(err, errPolicyHidden):
		b.log.Info("политика вытеснения Redis шины не проверена: CONFIG GET недоступен; "+
			"при maxmemory-policy allkeys-* каждое вытеснение потока шины — Resync и переподключение клиентов",
			slog.Any("error", err))
	case err != nil:
		return false
	case evictsAny(policy):
		b.log.Warn("maxmemory-policy Redis шины вытесняет любые ключи, и поток шины тоже: "+
			"каждое вытеснение — Resync и переподключение клиентов",
			slog.String("policy", policy),
			slog.String("advice", "noeviction или volatile-*; Redis, общему с кешем портала, — "+
				"отдельный Redis под шину; maxmemory — с запасом на поток: темп публикаций × "+
				"размер конверта × bus.retention (docs/deployment.md §2.4)"))
	}
	return true
}
