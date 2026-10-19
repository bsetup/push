package transport

import (
	"bsetup-push/internal/protocol/pb"
)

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
