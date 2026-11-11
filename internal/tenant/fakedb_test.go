package tenant

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
)

// fakeTable — таблица арендаторов в виде драйвера database/sql: чтение
// отдаёт заданные строки или, как таблица под блокировкой, ждёт отмены
// контекста. Живая база здесь не нужна: проверяется поведение источника, а не
// SQL (запрос на живой sqlite и SQL-базах проверяют пакеты драйверов).
type fakeTable struct {
	mu   sync.Mutex
	rows [][]driver.Value
	hang bool

	reads atomic.Int32
}

// row — строка таблицы в порядке колонок запроса источника.
func row(id, key string, enabled bool) []driver.Value {
	return []driver.Value{id, "", key, "", "", "", enabled}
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

func (c *fakeConn) QueryContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	c.table.reads.Add(1)
	if c.table.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &fakeRows{rows: c.table.snapshot()}, nil
}

type fakeRows struct {
	rows [][]driver.Value
	next int
}

func (r *fakeRows) Columns() []string {
	return []string{"id", "name", "sign_key", "algo", "hosts", "client_id", "enabled"}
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
