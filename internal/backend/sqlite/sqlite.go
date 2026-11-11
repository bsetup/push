// Package sqlite — драйвер порта Store поверх файла SQLite
// (docs/architecture.md §3). Работает через modernc.org/sqlite: чистый Go без
// cgo, поэтому статическая сборка с CGO_ENABLED=0 сохраняется (NFR-27).
//
// Строка подключения — путь к файлу базы; каталог создаётся при открытии.
// Базы в памяти (":memory:") не поддерживаются: каждое соединение пула
// получило бы собственную пустую базу, и хранилище молча раздвоилось бы.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // драйвер database/sql регистрируется под именем "sqlite"
)

// Pool — срок одной операции и предел пула соединений с файлом базы
// (store.op_timeout, store.max_open_conns). Ноль — умолчание.
type Pool struct {
	OpTimeout    time.Duration
	MaxOpenConns int
}

const (
	// Умолчания границ — те же, что у ключей конфигурации: нулевой срок
	// отказывал бы каждой операции, а нулевой предел database/sql понимает
	// как «без предела».
	defaultOpTimeout    = 5 * time.Second
	defaultMaxOpenConns = 32

	// maxIdleConns — сколько простаивающих соединений пул держит открытыми, как
	// у sqldb. Умолчание database/sql — два: волна докачки из десятков
	// читателей закрывала бы остальные и открывала заново, с прагмами и пустым
	// кэшем страниц (СК-344). Срок простоя и жизни соединению не задан
	// сознательно: у локального файла нет сервера, который закрыл бы
	// соединение за спиной пула или подменил адрес.
	maxIdleConns = 10
)

// configure задаёт пределы пула соединений.
func (p Pool) configure(db *sql.DB) {
	db.SetMaxOpenConns(p.MaxOpenConns)
	db.SetMaxIdleConns(min(maxIdleConns, p.MaxOpenConns))
}

func (p Pool) withDefaults() Pool {
	if p.OpTimeout <= 0 {
		p.OpTimeout = defaultOpTimeout
	}
	if p.MaxOpenConns <= 0 {
		p.MaxOpenConns = defaultMaxOpenConns
	}
	return p
}

// Open открывает базу по строке подключения из конфигурации, дополняя её
// параметрами, без которых драйвер работает неверно под нагрузкой: WAL
// (читатели не блокируют писателя), busy_timeout (одновременная запись ждёт, а
// не отваливается SQLITE_BUSY) и immediate-транзакции (блокировка берётся
// сразу, поэтому две транзакции не встречаются на попытке повысить блокировку
// с чтения до записи). Заданное оператором значение не переопределяется.
//
// Каталог файла создаётся: в пресете standalone база заводится при первом
// запуске, и отказ «нет такого каталога» был бы единственным препятствием.
func Open(ctx context.Context, dsn string, p Pool) (*sql.DB, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("sqlite: пустая строка подключения — драйверу нужен путь к файлу базы")
	}
	p = p.withDefaults()
	path, query, _ := strings.Cut(dsn, "?")
	if err := ensureDir(path); err != nil {
		return nil, err
	}
	params, err := withDefaults(query, p)
	if err != nil {
		return nil, fmt.Errorf("sqlite: разбор параметров строки подключения: %w", err)
	}

	db, err := sql.Open("sqlite", path+"?"+params)
	if err != nil {
		return nil, fmt.Errorf("sqlite: открытие базы %q: %w", path, err)
	}
	p.configure(db)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: база %q недоступна: %w", path, err)
	}
	return db, nil
}

// ensureDir создаёт каталог файла базы. Путь в форме URI (file:...) приводится
// к обычному: каталог у них общий.
func ensureDir(path string) error {
	path = strings.TrimPrefix(path, "file:")
	dir := filepath.Dir(path)
	if dir == "" || dir == "." {
		return nil
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("sqlite: каталог базы %q: %w", dir, err)
	}
	return nil
}

// defaultPragmas — прагмы соединения, применяемые, если оператор не задал свои.
// busy_timeout среди них нет: его умолчание — срок операции (withDefaults).
var defaultPragmas = []string{
	"journal_mode(WAL)",
	"synchronous(NORMAL)",
	// Журнал WAL после контрольной точки обрезается до этого размера, а не
	// остаётся на диске таким, каким его раздуло пиковой нагрузкой (П5-11).
	"journal_size_limit(67108864)",
}

// withDefaults дополняет строку подключения умолчаниями. busy_timeout равен
// сроку операции: ожидание чужой блокировки файла идёт внутри SQLite, и отмену
// контекста драйвер замечает только после него — с пятью секундами
// store.op_timeout меньше пяти секунд не действовал бы вовсе.
func withDefaults(query string, p Pool) (string, error) {
	q, err := url.ParseQuery(query)
	if err != nil {
		return "", err
	}
	pragmas := append([]string{fmt.Sprintf("busy_timeout(%d)", p.OpTimeout.Milliseconds())}, defaultPragmas...)
	for _, pragma := range pragmas {
		name, _, _ := strings.Cut(pragma, "(")
		if !hasPragma(q["_pragma"], name) {
			q.Add("_pragma", pragma)
		}
	}
	if q.Get("_txlock") == "" {
		q.Set("_txlock", "immediate")
	}
	return q.Encode(), nil
}

func hasPragma(pragmas []string, name string) bool {
	for _, p := range pragmas {
		if strings.HasPrefix(strings.TrimSpace(strings.ToLower(p)), name) {
			return true
		}
	}
	return false
}

// ttlSeconds переводит горизонт в единицы поля expiry — uint32 секунд.
// Обе границы отобраны явно: длительность шире uint32 по обе стороны, а
// молчаливое переполнение дало бы потолок в несколько секунд вместо суток.
func ttlSeconds(d time.Duration) uint32 {
	switch sec := int64(d / time.Second); {
	case sec <= 0:
		return 0
	case sec >= math.MaxUint32:
		return math.MaxUint32
	default:
		return uint32(sec)
	}
}
