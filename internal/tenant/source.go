package tenant

import (
	"context"
	"database/sql"
	"errors"

	"bsetup-push/internal/config"
)

// ConfigSource отдаёт арендаторов из массива [[tenant]] уже разобранного
// конфига. Наследование лимитов и умолчание enabled выполняет пакет config
// при разборе файла — источник переносит записи дословно.
type ConfigSource struct {
	tenants []config.Tenant
}

func NewConfigSource(tenants []config.Tenant) *ConfigSource {
	return &ConfigSource{tenants: tenants}
}

func (s *ConfigSource) Load(_ context.Context) ([]Tenant, error) {
	out := make([]Tenant, 0, len(s.tenants))
	for _, t := range s.tenants {
		out = append(out, Tenant{
			ID:       t.ID,
			Name:     t.Name,
			Key:      Secret(t.Key),
			Algo:     t.Algo,
			Hosts:    append([]string(nil), t.Hosts...),
			ClientID: t.ClientID,
			Enabled:  t.Enabled,
			Limits:   t.Limits,
		})
	}
	return out, nil
}

// SQLSource — источник арендаторов из таблицы БД поверх database/sql. В шаге
// 2 это осознанная заглушка, фиксирующая форму интерфейса; рабочая реализация
// приходит с первым SQL-драйвером (sqlite, шаг 4; MySQL/PostgreSQL — шаг 11).
// Load отвечает явной ошибкой, а не пустым списком: тихая пустота маскировала
// бы невозможность прочитать арендаторов (NFR-13).
type SQLSource struct {
	db *sql.DB
}

func NewSQLSource(db *sql.DB) *SQLSource { return &SQLSource{db: db} }

var errSQLSourceNotImplemented = errors.New(
	"источник арендаторов из БД появится вместе с первым SQL-драйвером (шаг 4)")

func (s *SQLSource) Load(_ context.Context) ([]Tenant, error) {
	return nil, errSQLSourceNotImplemented
}
