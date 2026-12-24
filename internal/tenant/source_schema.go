package tenant

import (
	"context"
	"errors"
	"slices"
)

// publishColumns — колонки защиты публикации (ADR-0075). Их нет у таблицы,
// заведённой сборкой до 1.0.0: до тега правки DDL идут в первый шаг схемы
// (ADR-0034), и записанная версия 1 старой таблицы миграцией не дополняется.
var publishColumns = []string{"publish_auth", "publish_secret"}

// errTableBeforePublishAuth — запрос источника отказал, потому что таблица
// заведена сборкой до 1.0.0. Без этого текста оператор видел бы «no such
// column» драйвера и искал бы опечатку в запросе, а не в схеме.
var errTableBeforePublishAuth = errors.New("чтение таблицы арендаторов: таблица арендаторов создана сборкой до " +
	"1.0.0 — в ней нет колонок publish_auth и publish_secret (ADR-0075): пересоздайте её по схеме " +
	"site/content/docs/configuration/params.md, раздел «Таблица tenants», и перенесите строки или добавьте обе колонки — " +
	"ALTER TABLE tenants ADD COLUMN <колонка> TEXT NOT NULL DEFAULT '', у MySQL VARCHAR(255); " +
	"схему, заведённую до 1.0.0, процесс не дополняет (ADR-0034)")

// predatesPublishAuth отвечает, что таблица tenants есть, а колонок защиты
// публикации в ней нет. Спрашивается только после отказа запроса источника,
// чтобы не читать лишнего на каждой перезагрузке. Запрос один и переносимый:
// имена колонок отдаёт сам database/sql, и диалекта знать не нужно. Отказ и
// этого запроса (нет таблицы, нет связи, истёк срок) — ответ «нет», и
// вызывающий вернёт исходную ошибку.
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
