package tenant

import (
	"context"
	"log/slog"
)

// unreachableMessage — текст записи о недостижимом арендаторе.
const unreachableMessage = "арендатор без hosts и client_id недостижим: при нескольких арендаторах его запросы " +
	"получат 4025"

// warnUnreachable пишет предупреждение о каждом включённом арендаторе снимка
// без hosts и client_id, когда арендаторов больше одного: Resolve отдаёт
// любой запрос только единственному арендатору, а при соседях находит его
// лишь по clientId или Host (FR-41) — такой получает 4025 на каждый запрос, и
// публикации его портала теряются молча. Соседом считается и отключённый
// арендатор: единственного Resolve выбирает из всего союза. Валидатор
// конфигурации предупреждает о том же для [[tenant]], но таблицу арендаторов
// не видит — союз источников видит только реестр.
//
// Предупреждение — одно на арендатора, пока он недостижим, а не на каждую
// перезагрузку: таблицу реестр перечитывает каждые tenants.reload_interval, и
// запись на каждое чтение утопила бы остальные — тот же уговор, что у
// короткого ключа таблицы (SQLSource.warnShortKeys). Помнится последний
// применённый снимок: арендатор, ставший достижимым или ушедший, забывается,
// и снова потерявший признаки предупредит заново. Ключа в записи нет (NFR-22).
func (r *Registry) warnUnreachable(ctx context.Context, snap *snapshot) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := map[string]bool{}
	if snap.single == nil {
		for _, t := range snap.list {
			if !t.Enabled || len(t.Hosts) > 0 || t.ClientID != "" {
				continue
			}
			now[t.ID] = true
			if r.unreachable[t.ID] {
				continue
			}
			r.log.LogAttrs(
				ctx,
				slog.LevelWarn,
				unreachableMessage,
				slog.String("tenant", t.ID),
				slog.Int("tenants", len(snap.list)),
				slog.String("reason", "задайте hosts (домен портала) или client_id (FR-41)"),
			)
		}
	}
	r.unreachable = now
}
