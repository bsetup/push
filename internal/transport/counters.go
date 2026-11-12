package transport

// Counters — живые соединения процесса глазами транспорта: они попадают в
// запись процесса в реестре и в вывод inspect -processes. Считает их
// транспорт, а не реестр соединений: транспорт у соединения знает только он,
// и протаскивать этот признак через ядро в hub пришлось бы ради
// единственного счётчика. Интерфейс объявлен здесь, у потребителя (NFR-08);
// ведёт счётчики internal/stats.
type Counters interface {
	WebSocketOpened()
	WebSocketClosed()
	PollingOpened()
	PollingClosed()
}

// nopCounters — счётчики процесса, которых нет: транспорт собирается и без
// статистики, а разыменование nil на каждом соединении стоило бы дороже
// пустого вызова.
type nopCounters struct{}

func (nopCounters) WebSocketOpened() {}
func (nopCounters) WebSocketClosed() {}
func (nopCounters) PollingOpened()   {}
func (nopCounters) PollingClosed()   {}
