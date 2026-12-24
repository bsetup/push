package protocol

import (
	"encoding/hex"
	"strings"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
)

const infoSubscribers = "1"

const infoSize = len(`{"channel":"`) + 2*len(channel.ID{}) + len(`","subscribers":`) +
	len(infoSubscribers) + len(`}`) + len(`,`)

// Поля ответа порождены сервером: hex и число не требуют JSON-экранирования.
func EncodeChannelInfos(channels []*pb.ChannelStats) string {
	var b strings.Builder
	b.Grow(len(`{"infos":[`) + len(channels)*infoSize + len(`]}`))
	b.WriteString(`{"infos":[`)

	first := true
	for _, ch := range channels {
		if !ch.GetIsOnline() || !ch.GetIsPrivate() {
			continue
		}
		if !first {
			b.WriteByte(',')
		}
		first = false

		b.WriteString(`{"channel":"`)
		b.WriteString(hex.EncodeToString(ch.GetId()))
		b.WriteString(`","subscribers":`)
		b.WriteString(infoSubscribers)
		b.WriteByte('}')
	}

	b.WriteString(`]}`)
	return b.String()
}
