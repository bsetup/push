package tenant

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// fakeTable — таблица арендаторов в виде драйвера database/sql: чтение
// отдаёт заданные строки или, как таблица под блокировкой, ждёт отмены
// контекста. Живая база не нужна: тест проверяет поведение источника, а запрос
// на живых sqlite и SQL-базах проверяют internal/backend/sqlite и sqldb.
//
// legacy — таблица, заведённая сборкой до 1.0.0: семь колонок без колонок
// защиты публикации. Запрос источника на ней отказывает, как отказал бы
// драйвер, а запрос имён колонок отвечает её семью колонками.
type fakeTable struct {
	mu     sync.Mutex
	rows   [][]driver.Value
	hang   bool
	legacy bool

	reads atomic.Int32
}

// tableColumns — колонки таблицы в порядке запроса источника.
var tableColumns = []string{
	"id", "name", "sign_key", "algo", "hosts", "client_id", "enabled", "publish_auth", "publish_secret",
}

// row — строка таблицы в порядке колонок запроса источника: арендатор с
// явным publish_auth = network, как его объявляет оператор при двух и более
// арендаторах (FR-62).
func row(id, key string, enabled bool) []driver.Value {
	return publishRow(id, key, enabled, "network", "")
}

// publishRow — строка таблицы с заданными колонками защиты публикации.
func publishRow(id, key string, enabled bool, auth, secret string) []driver.Value {
	return []driver.Value{id, "", key, "", "", "", enabled, auth, secret}
}

// set подменяет содержимое таблицы: так «оператор правит запись» между
// двумя загрузками.
func (f *fakeTable) set(rows ...[]driver.Value) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows = rows
}

func (f *fakeTable) snapshot() [][]driver.Value {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]driver.Value(nil), f.rows...)
}

// open отдаёт *sql.DB поверх таблицы и закрывает его по окончании теста.
func (f *fakeTable) open(t *testing.T) *sql.DB {
	t.Helper()
	db := sql.OpenDB(f)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func (f *fakeTable) Connect(context.Context) (driver.Conn, error) { return &fakeConn{table: f}, nil }
func (f *fakeTable) Driver() driver.Driver                        { return fakeDriver{} }

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("только через Connector")
}

type fakeConn struct{ table *fakeTable }

func (c *fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("не поддерживается")
}
func (c *fakeConn) Close() error { return nil }
func (c *fakeConn) Begin() (driver.Tx, error) {
	return nil, errors.New("не поддерживается")
}

func (c *fakeConn) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.table.reads.Add(1)
	if c.table.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if !c.table.isLegacy() {
		return &fakeRows{columns: tableColumns, rows: c.table.snapshot()}, nil
	}
	// Таблица сборки до 1.0.0: запрос, называющий колонки защиты публикации,
	// отказывает текстом драйвера, а запрос всех колонок отдаёт её семь.
	if strings.Contains(query, "publish_auth") {
		return nil, errors.New("no such column: publish_auth")
	}
	return &fakeRows{columns: tableColumns[:7]}, nil
}

func (f *fakeTable) isLegacy() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.legacy
}

type fakeRows struct {
	columns []string
	rows    [][]driver.Value
	next    int
}

func (r *fakeRows) Columns() []string {
	return r.columns
}
func (r *fakeRows) Close() error { return nil }

func (r *fakeRows) Next(dest []driver.Value) error {
	if r.next >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.next])
	r.next++
	return nil
}
