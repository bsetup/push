package sqldb

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"bsetup-push/internal/backend/sqlite"
)

// Pool — границы работы драйвера с СУБД: срок одной операции порта и предел
// пула соединений процесса (store.op_timeout, store.max_open_conns и те же
// ключи у presence). Без них одна зависшая строка счётчика держала бы каждую
// публикацию без срока, а пул открывал бы по соединению на публикацию — до
// «Too many connections» у портала на той же СУБД.
//
// ReadOnly — подключение только на чтение (inspect, ADR-0041): файл SQLite
// открывается без создания, схема не мигрирует, а лишь сверяется по версии.
type Pool struct {
	OpTimeout    time.Duration
	MaxOpenConns int
	ReadOnly     bool
}

const (
	// defaultOpTimeout и defaultMaxOpenConns — умолчания ключей op_timeout и
	// max_open_conns секций порта (config.defaultDriver). Ноль и отрицательное
	// значение означают «не задано»: нулевой срок отказывал бы каждой операции,
	// а нулевой предел database/sql понимает как «без предела».
	defaultOpTimeout    = 5 * time.Second
	defaultMaxOpenConns = 32

	// ioTimeout — умолчание срока одного чтения или записи сокета MySQL:
	// страховка от соединения, брошенного сервером без FIN, там, где срока
	// контекста нет или он длинный. Срок длиннее defaultOpTimeout: порция
	// сборщика мусора (gcBatchTimeout) и шаг миграции могут идти дольше срока
	// операции, и такой же срок сокета обрывал бы их на медленном диске.
	ioTimeout = 30 * time.Second

	// Простаивающие соединения не держатся вечно: СУБД рвёт их по своему
	// таймауту, и пул из мёртвых соединений давал бы отказ на первой же
	// операции после затишья.
	maxIdleConns    = 10
	connMaxIdleTime = 5 * time.Minute

	// connMaxLifetime — срок жизни соединения, простаивает оно или нет.
	// Соединение под нагрузкой не простаивает никогда, и после переключения
	// СУБД по DNS — старый сервер жив, но только на чтение — процесс держался
	// бы за старый сервер до перезапуска, отказывая каждой записи. Срок тот
	// же, что у простоя: пул из defaultMaxOpenConns соединений пересоздаёт
	// около шести в минуту, это доли процента его работы.
	connMaxLifetime = 5 * time.Minute
)

func (p Pool) withDefaults() Pool {
	if p.OpTimeout <= 0 {
		p.OpTimeout = defaultOpTimeout
	}
	if p.MaxOpenConns <= 0 {
		p.MaxOpenConns = defaultMaxOpenConns
	}
	return p
}

// lockWait — срок ожидания блокировки строки на стороне сервера: на пятую
// часть короче срока операции. Отменённая клиентом операция закрывает своё
// соединение, а MySQL продолжает ждать блокировку до innodb_lock_wait_timeout
// (50 с) — и следующая публикация открывает соединение поверх висящего
// серверного потока. Сервер, сдающийся раньше клиента, возвращает обычную
// ошибку, и соединение остаётся в пуле.
func (p Pool) lockWait() time.Duration { return p.OpTimeout - p.OpTimeout/5 }

// connect собирает пул соединений диалекта без проверки связи (см. openPool).
func connect(ctx context.Context, d *dialect, dsn string, p Pool) (*sql.DB, error) {
	var (
		db  *sql.DB
		err error
	)
	switch d.name {
	case DriverMySQL:
		db, err = mysqlPool(dsn, p)
	case DriverPostgres:
		db, err = postgresPool(dsn, p)
	case DriverSQLite:
		if p.ReadOnly {
			db, err = sqlite.OpenReadOnly(ctx, dsn, sqlite.Pool{OpTimeout: p.OpTimeout, MaxOpenConns: p.MaxOpenConns})
			break
		}
		fallthrough
	default:
		// Параметры, без которых SQLite ведёт себя неверно под нагрузкой (WAL,
		// busy_timeout, immediate-транзакции), подставляет драйвер sqlite —
		// второго описания у них быть не должно.
		db, err = sqlite.Open(ctx, dsn, sqlite.Pool{OpTimeout: p.OpTimeout, MaxOpenConns: p.MaxOpenConns})
	}
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(p.MaxOpenConns)
	db.SetMaxIdleConns(min(maxIdleConns, p.MaxOpenConns))
	db.SetConnMaxIdleTime(connMaxIdleTime)
	db.SetConnMaxLifetime(connMaxLifetime)
	return db, nil
}

// mysqlPool открывает пул go-sql-driver/mysql и подставляет сроки, которых нет
// в строке подключения: подключению — срок операции, чтению и записи сокета —
// наибольший из ioTimeout и срока операции, ожиданию блокировки строки на
// сервере — lockWait. Заданное оператором не переопределяется.
func mysqlPool(dsn string, p Pool) (*sql.DB, error) {
	target, err := mysqlDSN(dsn)
	if err != nil {
		return nil, err
	}
	cfg, err := gomysql.ParseDSN(target)
	if err != nil {
		return nil, fmt.Errorf("sqldb: открытие базы (%s): %w", DriverMySQL, err)
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = p.OpTimeout
	}
	if cfg.ReadTimeout == 0 {
		cfg.ReadTimeout = max(ioTimeout, p.OpTimeout)
	}
	if cfg.WriteTimeout == 0 {
		cfg.WriteTimeout = max(ioTimeout, p.OpTimeout)
	}
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	if _, set := cfg.Params["innodb_lock_wait_timeout"]; !set {
		// У MySQL срок ожидания блокировки — целые секунды, не меньше одной.
		cfg.Params["innodb_lock_wait_timeout"] = strconv.Itoa(max(1, int(p.lockWait()/time.Second)))
	}
	connector, err := gomysql.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("sqldb: открытие базы (%s): %w", DriverMySQL, err)
	}
	return sql.OpenDB(connector), nil
}

// postgresPool открывает пул pgx и подставляет параметры, которых нет в строке
// подключения: подключению — срок операции, ожиданию блокировки на сервере —
// lockWait. Отменённую по сроку операцию pgx обрывает сроком сокета и
// закрывает соединение, послав серверу запрос отмены (pgconn, asyncClose):
// серверный процесс бросает операцию вместе с клиентом. Ожидание, которое
// сервер обрывает раньше клиента, оставляет соединение в пуле.
//
// Уровень изоляции сессии — READ COMMITTED, какой бы ни стоял по умолчанию у
// сервера, базы или роли: партия держит порядок mid строкой счётчика под
// блокировкой (ADR-0040), а при REPEATABLE READ и SERIALIZABLE PostgreSQL
// отвечает отказом 40001 на UPDATE строки, изменённой соседней транзакцией
// после снимка, и на вставку строки, заведённой соседом после снимка. Партии
// нескольких процессов одного арендатора отказывали бы. Уровень и срок,
// заданные оператором параметром строки подключения или строкой options (в
// адресе либо PGOPTIONS), не переопределяются (pgParamSet).
func postgresPool(dsn string, p Pool) (*sql.DB, error) {
	target, err := postgresDSN(dsn)
	if err != nil {
		return nil, err
	}
	cfg, err := pgx.ParseConfig(target)
	if err != nil {
		// Отказ разбора pgx цитирует фрагменты строки, в том числе хвост
		// пароля с «?»: в текст не попадает ни строка, ни её часть (NFR-22,
		// postgresRefusal).
		return nil, postgresRefusal(err)
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = p.OpTimeout
	}
	if !pgParamSet(cfg.RuntimeParams, "lock_timeout") {
		cfg.RuntimeParams["lock_timeout"] = strconv.FormatInt(max(1, p.lockWait().Milliseconds()), 10)
	}
	if !pgParamSet(cfg.RuntimeParams, "default_transaction_isolation") {
		cfg.RuntimeParams["default_transaction_isolation"] = "read committed"
	}
	return stdlib.OpenDB(*cfg), nil
}
