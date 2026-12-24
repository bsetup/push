package tenant

import (
	"context"
	"log/slog"

	"bsetup-push/internal/config"
)

const shortKeyMessage = "ключ арендатора из таблицы короче допустимого"

// Одно предупреждение на арендатора и смену ключа: logrepeat повторил бы
// его по истечении окна при каждом периодическом чтении таблицы.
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
