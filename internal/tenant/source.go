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

// ConfigSource отдаёт арендаторов из массива [[tenant]] уже разобранного
// конфига. Наследование лимитов и умолчание enabled выполняет пакет config
// при разборе файла — источник переносит записи дословно.
//
// Список подменяется целиком (Replace): перечитывание конфигурации по SIGHUP
// кладёт свежий, а применяет его следующий Registry.Reload (FR-57). Подмена
// атомарна: Load, идущий одновременно с ней, видит один из двух списков
// целиком, а не смесь. Нулевое значение — источник без арендаторов.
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

// SQLSource — источник арендаторов из таблицы БД поверх database/sql. Запрос
// один на все диалекты: имена колонок общие, параметров нет, поэтому
// реализация не знает, лежит за ней SQLite, MySQL или PostgreSQL. Схему
// таблицы заводит драйвер, ему же принадлежит DDL.
//
// Собственных лимитов у записи в таблице нет: арендатор из БД наследует общую
// секцию [limits], которую источник получает при создании, так же как
// арендатор из [[tenant]] наследует её при разборе конфига.
//
// Load отвечает явной ошибкой, а не пустым списком: тихая пустота означала бы
// «арендаторов нет», и при source = "both" реестр молча остался бы с одними
// арендаторами конфигурации, без порталов таблицы (NFR-13). Чтение ограничено
// сроком loadTimeout: оно идёт при старте, в inspect и в каждом цикле
// перезагрузки, и таблица, вставшая за блокировкой, не должна держать ни одно
// из трёх без срока (NFR-13).
//
// Ключи записей таблицы валидатор конфигурации не видит, поэтому о ключе короче
// config.MinKeyBytes предупреждает сам источник (ADR-0060): один раз на
// арендатора и смену ключа, а не на каждое перечитывание.
type SQLSource struct {
	db     *sql.DB
	limits config.Limits
	log    *slog.Logger

	// mu охраняет short: Load зовут цикл перезагрузки, старт и тесты.
	mu    sync.Mutex
	short map[string]Secret
}

// loadTimeout — срок одного чтения таблицы арендаторов. Он равен умолчанию
// op_timeout драйверов (defaultOpTimeout у sqldb и sqlite): подключение к
// таблице открывается без собственного ключа срока (Pool с нулевым
// OpTimeout), а серверные пределы ожидания блокировки, lock_timeout и
// busy_timeout, драйверы выводят из того же срока. Читается небольшая таблица
// целиком, и дольше этого срока ей отвечать незачем. Если срок контекста
// вызывающего короче, действует он: WithTimeout берёт ближайший (у цикла
// перезагрузки это tenants.reload_interval, см. app.reloadWithin).
const loadTimeout = 5 * time.Second

// NewSQLSource собирает источник. log — логгер предупреждений источника; nil —
// slog.Default().
func NewSQLSource(db *sql.DB, limits config.Limits, log *slog.Logger) *SQLSource {
	if log == nil {
		log = slog.Default()
	}
	return &SQLSource{db: db, limits: limits, log: log}
}

// tenantsQuery — запрос источника. Порядок по идентификатору делает загрузку
// воспроизводимой: реестр отвергает союз арендаторов по первому конфликту, и
// без порядка сообщение об ошибке зависело бы от того, как СУБД вернула
// строки.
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
			// hosts — список через запятую: отдельная таблица связей ради
			// поля, которое читается целиком и правится руками, усложнила бы
			// и схему, и ручную правку записи оператором.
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
