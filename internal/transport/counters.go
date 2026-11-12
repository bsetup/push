package transport

import (
	"bsetup-push/internal/protocol/pb"
)

// Counters — счётчики процесса глазами транспорта (docs/compatibility.md §9.2).
// Живые соединения считает он, а не реестр соединений: транспорт у соединения
// знает только транспорт, и протаскивать этот признак через ядро в hub
// пришлось бы ради единственного счётчика. Интерфейс объявлен здесь, у
// потребителя (NFR-08); ведёт счётчики internal/stats.
type Counters interface {
	// Request считает команду по имени: incomingMessages, channelStats,
	// serverStats.
	Request(command string)

	WebSocketOpened()
	WebSocketClosed()
	PollingOpened()
	PollingClosed()
}

// nopCounters — счётчики процесса, которых нет: транспорт собирается и без
// статистики, а разыменование nil на каждом соединении стоило бы дороже
// пустого вызова.
type nopCounters struct{}

func (nopCounters) Request(string)   {}
func (nopCounters) WebSocketOpened() {}
func (nopCounters) WebSocketClosed() {}
func (nopCounters) PollingOpened()   {}
func (nopCounters) PollingClosed()   {}

// Имена команд в суточных счётчиках — те же, что у оригинала: ключом там
// служит имя поля oneof (application.js:341), а два текстовых маршрута
// называют себя сами (routing.js:63,157).
const (
	commandIncomingMessages = "incomingMessages"
	commandChannelStats     = "channelStats"
	commandServerStats      = "serverStats"
	commandRegistration     = "registration"
)

// countBatch считает команды батча — по записи на Request, а не на запрос:
// исполняются все Request батча, а не только первый (ADR-0032), и счёт тоже.
//
// Счёт стоит до разбора батча ядром, как и у оригинала, где incrementRequest
// вызывается раньше validateChannels: команда, отвергнутая проверкой каналов,
// в счётчике остаётся. Незаполненный oneof не считается вовсе — имени у него
// нет, а «unknown» в этом счётчике не предусмотрен.
func (s *Server) countBatch(batch *pb.RequestBatch) {
	for _, r := range batch.GetRequests() {
		if name := commandName(r); name != "" {
			s.counters.Request(name)
		}
	}
}

func commandName(r *pb.Request) string {
	switch r.GetCommand().(type) {
	case *pb.Request_IncomingMessages:
		return commandIncomingMessages
	case *pb.Request_ChannelStats:
		return commandChannelStats
	case *pb.Request_ServerStats:
		return commandServerStats
	case *pb.Request_Registration:
		return commandRegistration
	default:
		return ""
	}
}
