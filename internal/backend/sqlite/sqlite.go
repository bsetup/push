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
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // драйвер database/sql регистрируется под именем "sqlite"
)

const (
	// maxPerKey и maxTotal — пределы докачки (FR-30): не более ста сообщений
	// на ключ индекса и не более двухсот суммарно. В оригинале оба зашиты в
	// код, и у нас они тоже не настраиваются. Числа принадлежат контракту
	// порта, а не драйверу: каждая реализация объявляет их у себя, а
	// совпадение держит общий контрактный набор тестов (NFR-10).
	maxPerKey = 100
	maxTotal  = 200

	// defaultTTL — умолчание обоих горизонтов (FR-33). Нулевое значение в
	// Options означает «не задано»: горизонт в ноль секунд протухал бы всё
	// сразу.
	defaultTTL = 24 * time.Hour
)

// Options — параметры драйвера. Часы вынесены полем потому, что состав mid
// завязан на время хранилища (ADR-0002): у sqlite база живёт внутри процесса,
// поэтому часы процесса и есть часы файла базы.
type Options struct {
	MessageTTL time.Duration
	ChannelTTL time.Duration
	Now        func() time.Time
	Logger     *slog.Logger
}

// Store — история сообщений в файле SQLite.
type Store struct {
	db                *sql.DB
	now               func() time.Time
	messageTTL        time.Duration
	channelTTL        time.Duration
	messageTTLSeconds uint32
	log               *slog.Logger
}

// NewStore открывает файл базы и приводит схему к актуальной.
func NewStore(ctx context.Context, dsn string, o Options) (*Store, error) {
	db, err := Open(ctx, dsn)
	if err != nil {
		return nil, err
	}
	if err := migrate(ctx, db, storeSchema); err != nil {
		_ = db.Close()
		return nil, err
	}

	s := &Store{
		db:         db,
		now:        o.Now,
		messageTTL: o.MessageTTL,
		channelTTL: o.ChannelTTL,
		log:        o.Logger,
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.messageTTL <= 0 {
		s.messageTTL = defaultTTL
	}
	if s.channelTTL <= 0 {
		s.channelTTL = defaultTTL
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	s.messageTTLSeconds = ttlSeconds(s.messageTTL)
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Ping отвечает на вопрос /readyz о доступности порта: спрашивается сама база,
// а не драйвер, — иначе отобранный файл остался бы «доступным» (NFR-17).
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// Open открывает базу по строке подключения из конфигурации, дополняя её
// параметрами, без которых драйвер работает неверно под нагрузкой: WAL
// (читатели не блокируют писателя), busy_timeout (одновременная запись ждёт, а
// не отваливается SQLITE_BUSY) и immediate-транзакции (блокировка берётся
// сразу, поэтому две транзакции не встречаются на попытке повысить блокировку
// с чтения до записи). Заданное оператором значение не переопределяется.
//
// Каталог файла создаётся: в пресете standalone база заводится при первом
// запуске, и отказ «нет такого каталога» был бы единственным препятствием.
func Open(ctx context.Context, dsn string) (*sql.DB, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("sqlite: пустая строка подключения — драйверу нужен путь к файлу базы")
	}
	path, query, _ := strings.Cut(dsn, "?")
	if err := ensureDir(path); err != nil {
		return nil, err
	}
	params, err := withDefaults(query)
	if err != nil {
		return nil, fmt.Errorf("sqlite: разбор параметров строки подключения: %w", err)
	}

	db, err := sql.Open("sqlite", path+"?"+params)
	if err != nil {
		return nil, fmt.Errorf("sqlite: открытие базы %q: %w", path, err)
	}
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
var defaultPragmas = []string{
	"busy_timeout(5000)",
	"journal_mode(WAL)",
	"synchronous(NORMAL)",
}

func withDefaults(query string) (string, error) {
	q, err := url.ParseQuery(query)
	if err != nil {
		return "", err
	}
	for _, pragma := range defaultPragmas {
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

// migrate применяет схему. Все выражения идемпотентны (IF NOT EXISTS), поэтому
// открытие существующей базы ничего не меняет, а отдельная таблица версий не
// нужна до первой несовместимой правки схемы.
func migrate(ctx context.Context, db *sql.DB, schema []string) error {
	for _, stmt := range schema {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("sqlite: применение схемы: %w", err)
		}
	}
	return nil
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
