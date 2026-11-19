package tenant

import (
	"context"
	"log/slog"

	"bsetup-push/internal/config"
)

// shortKeyMessage — текст записи о коротком ключе арендатора из таблицы.
const shortKeyMessage = "ключ арендатора из таблицы короче допустимого"

// warnShortKeys пишет предупреждение о каждом действующем арендаторе таблицы,
// чей ключ короче config.MinKeyBytes, и только если о таком же ключе этого
// арендатора ещё не говорилось: цикл перезагрузки читает таблицу каждые
// tenants.reload_interval, и запись на каждое чтение утопила бы остальные.
// Окно прореживателя (logrepeat) для этого не годится: по его истечении запись
// повторилась бы, а нужна одна запись на арендатора и смену ключа.
//
// Помнится только то, что видно в последней удачной загрузке: арендатор,
// получивший длинный ключ или ушедший из таблицы, забывается, и вернувшийся
// слабый ключ предупредит снова. Отключённый арендатор не обслуживается, его
// ключ не действует, и предупреждения о нём нет, как у ключей файла.
// Значения ключа в записи нет (NFR-22, ADR-0060).
func (s *SQLSource) warnShortKeys(ctx context.Context, loaded []Tenant) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := map[string]Secret{}
	for _, t := range loaded {
		if !t.Enabled || !config.IsShortSigningKey(string(t.Key)) {
			continue
		}
		now[t.ID] = t.Key
		if known, ok := s.short[t.ID]; ok && known == t.Key {
			continue
		}
		s.log.LogAttrs(
			ctx,
			slog.LevelWarn,
			shortKeyMessage,
			slog.String("tenant", t.ID),
			slog.Int("min_bytes", config.MinKeyBytes),
			slog.String(
				"reason",
				"подпись коротким ключом подбирается быстрее — задайте на портале случайный ключ длиннее (ADR-0060)",
			),
		)
	}
	s.short = now
}
