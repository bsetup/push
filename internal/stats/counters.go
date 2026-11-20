// Package stats — наблюдаемость процесса: метрики Prometheus, счётчики его
// соединений и запись, которую он публикует о себе в реестре процессов порта
// Presence; запись читают восстановление шины (ADR-0044) и inspect -processes.
// Счётчики соединений ведёт транспорт, а запись собирает и публикует
// лайфсайкл процесса; пакет ни того, ни другого не знает, ему передают
// функции и порт.
package stats

import "sync/atomic"

// Counters — живые соединения процесса по транспортам: растут на подключении и
// убывают на отключении. Видны в записи процесса и в выводе inspect.
type Counters struct {
	websockets atomic.Int64
	pollings   atomic.Int64
}

func NewCounters() *Counters { return &Counters{} }

// WebSocketOpened и остальные три — учёт живых соединений по транспортам.
// Считает их транспорт, а не реестр соединений: транспорт соединения знает
// только он, и протаскивать этот признак через ядро в hub пришлось бы ради
// единственного счётчика.
func (c *Counters) WebSocketOpened() { c.websockets.Add(1) }
func (c *Counters) WebSocketClosed() { c.websockets.Add(-1) }
func (c *Counters) PollingOpened()   { c.pollings.Add(1) }
func (c *Counters) PollingClosed()   { c.pollings.Add(-1) }

// Connections — живые соединения по транспортам на этот момент.
func (c *Counters) Connections() (websockets, pollings int) {
	return int(c.websockets.Load()), int(c.pollings.Load())
}
