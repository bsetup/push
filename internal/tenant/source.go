package tenant

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bsetup-push/internal/config"
)

// ConfigSource с нулевым значением не содержит арендаторов.
type ConfigSource struct {
	tenants atomic.Pointer[[]config.Tenant]
}

func NewConfigSource(tenants []config.Tenant) *ConfigSource {
	s := &ConfigSource{}
	s.Replace(tenants)
	return s
}

// Replace подменяет список арендаторов источника. Срез копируется: вызывающий
// волен менять свой и дальше, а реестр читает список без блокировки.
func (s *ConfigSource) Replace(tenants []config.Tenant) {
	list := slices.Clone(tenants)
	s.tenants.Store(&list)
}

func (s *ConfigSource) Load(_ context.Context) ([]Tenant, error) {
	var tenants []config.Tenant
	if list := s.tenants.Load(); list != nil {
		tenants = *list
	}
	out := make([]Tenant, 0, len(tenants))
	for _, t := range tenants {
		out = append(out, Tenant{
			ID:            t.ID,
			Name:          t.Name,
			Key:           Secret(t.Key),
			Algo:          t.Algo,
			Hosts:         append([]string(nil), t.Hosts...),
			ClientID:      t.ClientID,
			Enabled:       t.Enabled,
			Limits:        t.Limits,
			PublishAuth:   t.PublishAuth,
			PublishSecret: Secret(t.PublishSecret),
		})
	}
	return out, nil
}

type SQLSource struct {
	db     *sql.DB
	limits config.Limits
	log    *slog.Logger

	// mu охраняет short: Load зовут цикл перезагрузки, старт и тесты.
	mu    sync.Mutex
	short map[string]Secret
}

// loadTimeout совпадает с умолчанием op_timeout драйверов: их серверные
// пределы ожидания блокировки выводятся из этого срока.
const loadTimeout = 5 * time.Second

// NewSQLSource использует slog.Default(), если log равен nil.
func NewSQLSource(db *sql.DB, limits config.Limits, log *slog.Logger) *SQLSource {
	if log == nil {
		log = slog.Default()
	}
	return &SQLSource{db: db, limits: limits, log: log}
}

// Порядок обеспечивает воспроизводимый выбор первого конфликта реестра.
const tenantsQuery = `SELECT id, name, sign_key, algo, hosts, client_id, enabled, publish_auth, publish_secret ` +
	`FROM tenants ORDER BY id`

var errNoTenantDatabase = errors.New(
	"источнику арендаторов из БД не передано подключение: проверьте tenants.dsn")

func (s *SQLSource) Load(ctx context.Context) ([]Tenant, error) {
	if s.db == nil {
		return nil, errNoTenantDatabase
	}

	ctx, cancel := context.WithTimeout(ctx, loadTimeout)
	defer cancel()

	rows, err := s.db.QueryContext(ctx, tenantsQuery)
	if err != nil {
		if s.predatesPublishAuth(ctx) {
			return nil, errTableBeforePublishAuth
		}
		return nil, fmt.Errorf("чтение таблицы арендаторов: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Tenant
	for rows.Next() {
		var (
			t      Tenant
			key    string
			secret string

			hosts string
		)
		if err := rows.Scan(
			&t.ID, &t.Name, &key, &t.Algo, &hosts, &t.ClientID, &t.Enabled, &t.PublishAuth, &secret,
		); err != nil {
			return nil, fmt.Errorf("чтение таблицы арендаторов: %w", err)
		}
		t.Key = Secret(key)
		t.PublishSecret = Secret(secret)
		t.Hosts = splitHosts(hosts)
		t.Limits = s.limits
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("чтение таблицы арендаторов: %w", err)
	}
	s.warnShortKeys(ctx, out)
	return out, nil
}

// Лишняя запятая в hosts не должна прерывать загрузку таблицы.
func splitHosts(hosts string) []string {
	var out []string
	for _, h := range strings.Split(hosts, ",") {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, h)
		}
	}
	return out
}
