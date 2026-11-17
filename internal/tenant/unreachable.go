package tenant

import (
	"context"
	"log/slog"

	"bsetup-push/internal/config"
)

// warnReach пишет предупреждения о достижимости арендаторов снимка по
// правилам FR-64 (config.ReachWarnings): среди нескольких обычных арендаторов
// — включённый без hosts (браузер найдёт его только префиксом пути /<id>/,
// иначе 4025), без hosts с id не из латинских букв (браузеру недостижим) и
// network рядом с basic (в него публикуют соседние порталы). Валидатор
// конфигурации предупреждает о том же для [[tenant]], но таблицу арендаторов
// не видит — союз источников видит только реестр.
//
// Запись — одна на арендатора и причину, пока причина держится, а не на
// каждую перезагрузку: таблицу реестр перечитывает каждые
// tenants.reload_interval, и запись на каждое чтение утопила бы остальные —
// тот же уговор, что у короткого ключа таблицы (SQLSource.warnShortKeys).
// Помнится последний применённый снимок: причина, ушедшая из него,
// забывается и, вернувшись, предупредит заново; новая причина у того же
// арендатора — своя запись. Ни ключа, ни секрета в записи нет (NFR-22).
func (r *Registry) warnReach(ctx context.Context, snap *snapshot) {
	for _, w := range r.unwarned(snap) {
		t := snap.list[w.Index]
		r.log.LogAttrs(
			ctx,
			slog.LevelWarn,
			"арендатор "+w.Issue.Summary(),
			slog.String("tenant", t.ID),
			slog.Int("tenants", len(snap.list)),
			slog.String("reason", w.Issue.Advice(t.ID)),
		)
	}
}

// unwarned — предупреждения снимка, которых не было в прошлом: память
// подменяется под блокировкой, а запись идёт после неё — журнал под мьютексом
// не пишется.
func (r *Registry) unwarned(snap *snapshot) []config.ReachWarning {
	r.mu.Lock()
	defer r.mu.Unlock()

	var fresh []config.ReachWarning
	now := map[string]bool{}
	for _, w := range config.ReachWarnings(snap.cloud, reachRules(snap.list)) {
		t := snap.list[w.Index]
		key := t.ID + "/" + string(w.Issue)
		now[key] = true
		if !r.warned[key] {
			fresh = append(fresh, w)
		}
	}
	r.warned = now
	return fresh
}

// reachRules — союз в том виде, в каком его проверяет config.ReachWarnings:
// ровно поля, которые читают правила достижимости, в порядке снимка.
func reachRules(list []Tenant) []config.Tenant {
	out := make([]config.Tenant, 0, len(list))
	for _, t := range list {
		out = append(out, config.Tenant{ID: t.ID, Hosts: t.Hosts, Enabled: t.Enabled, PublishAuth: t.PublishAuth})
	}
	return out
}
