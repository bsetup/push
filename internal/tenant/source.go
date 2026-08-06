package tenant

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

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

// SQLSource — источник арендаторов из таблицы БД поверх database/sql. Запрос
// один на все диалекты: имена колонок общие, параметров нет, поэтому
// реализация не знает, лежит за ней sqlite (шаг 4) или MySQL и PostgreSQL
// (шаг 11) — схему таблицы заводит драйвер, ему же принадлежит DDL.
//
// Собственных лимитов у записи в таблице нет: арендатор из БД наследует общую
// секцию [limits], которую источник получает при создании, — ровно так же, как
// арендатор из [[tenant]] наследует её при разборе конфига.
//
// Load отвечает явной ошибкой, а не пустым списком: тихая пустота означала бы
// «арендаторов нет», и реестр молча подставил бы неявного default вместо
// арендаторов портала (NFR-13).
type SQLSource struct {
	db     *sql.DB
	limits config.Limits
}

func NewSQLSource(db *sql.DB, limits config.Limits) *SQLSource {
	return &SQLSource{db: db, limits: limits}
}

// tenantsQuery — единственный запрос источника. Порядок по идентификатору
// делает загрузку воспроизводимой: реестр отвергает союз арендаторов по
// первому конфликту, и без порядка сообщение об ошибке зависело бы от того,
// как СУБД вернула строки.
const tenantsQuery = `SELECT id, name, sign_key, algo, hosts, client_id, enabled FROM tenants ORDER BY id`

var errNoTenantDatabase = errors.New(
	"источнику арендаторов из БД не передано подключение: проверьте tenants.dsn")

func (s *SQLSource) Load(ctx context.Context) ([]Tenant, error) {
	if s.db == nil {
		return nil, errNoTenantDatabase
	}

	rows, err := s.db.QueryContext(ctx, tenantsQuery)
	if err != nil {
		return nil, fmt.Errorf("чтение таблицы арендаторов: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Tenant
	for rows.Next() {
		var (
			t   Tenant
			key string
			// hosts — список через запятую: отдельная таблица связей ради
			// поля, которое читается целиком и правится руками, усложнила бы
			// и схему, и ручную правку записи оператором.
			hosts string
		)
		if err := rows.Scan(&t.ID, &t.Name, &key, &t.Algo, &hosts, &t.ClientID, &t.Enabled); err != nil {
			return nil, fmt.Errorf("чтение таблицы арендаторов: %w", err)
		}
		t.Key = Secret(key)
		t.Hosts = splitHosts(hosts)
		t.Limits = s.limits
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("чтение таблицы арендаторов: %w", err)
	}
	return out, nil
}

// splitHosts разбирает колонку hosts. Пробелы вокруг записей срезаются, пустые
// пропускаются: реестр отвергает пустой хост, и лишняя запятая в правке руками
// не должна ронять загрузку целиком.
func splitHosts(hosts string) []string {
	var out []string
	for _, h := range strings.Split(hosts, ",") {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, h)
		}
	}
	return out
}
