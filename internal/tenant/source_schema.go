package tenant

import (
	"context"
	"errors"
	"slices"
)

var publishColumns = []string{"publish_auth", "publish_secret"}

var errTableBeforePublishAuth = errors.New("чтение таблицы арендаторов: таблица арендаторов создана сборкой до " +
	"1.0.0 — в ней нет колонок publish_auth и publish_secret (ADR-0075): пересоздайте её по схеме " +
	"site/content/docs/configuration/params.md, раздел «Таблица tenants», и перенесите строки или добавьте обе колонки — " +
	"ALTER TABLE tenants ADD COLUMN <колонка> TEXT NOT NULL DEFAULT '', у MySQL VARCHAR(255); " +
	"схему, заведённую до 1.0.0, процесс не дополняет (ADR-0034)")

// При отказе диагностического запроса вызывающий вернёт исходную ошибку чтения.
func (s *SQLSource) predatesPublishAuth(ctx context.Context) bool {
	rows, err := s.db.QueryContext(ctx, `SELECT * FROM tenants WHERE 1 = 0`)
	if err != nil {
		return false
	}
	defer func() { _ = rows.Close() }()

	columns, err := rows.Columns()
	if err != nil || rows.Err() != nil {
		return false
	}
	for _, want := range publishColumns {
		if !slices.Contains(columns, want) {
			return true
		}
	}
	return false
}
