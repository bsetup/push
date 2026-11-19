package transport

// Counters — живые соединения процесса глазами транспорта: они попадают в
// запись процесса в реестре и в вывод inspect -processes. Считает их
// транспорт, а не реестр соединений: вид транспорта знает только он, и
// протаскивать его через ядро в hub пришлось бы ради единственного счётчика.
// Интерфейс объявлен здесь, у потребителя (NFR-08); ведёт счётчики
// internal/stats.
type Counters interface {
	WebSocketOpened()
	WebSocketClosed()
	PollingOpened()
	PollingClosed()
}

// nopCounters — счётчики на случай, когда статистики нет: транспорт
// собирается и без неё, а вызов через nil-интерфейс паниковал бы.
type nopCounters struct{}

func (nopCounters) WebSocketOpened() {}
func (nopCounters) WebSocketClosed() {}
func (nopCounters) PollingOpened()   {}
func (nopCounters) PollingClosed()   {}
