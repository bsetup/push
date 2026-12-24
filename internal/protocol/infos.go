package protocol

import (
	"encoding/hex"
	"strings"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
)

// infoSubscribers — значение поля subscribers. У оригинала это постоянная
// единица (connection.js:394): реального счётчика подписчиков нет ни у него,
// ни у нас, и воспроизводится заглушка (FR-52).
const infoSubscribers = "1"

// infoSize — запись одного канала в ответе: идентификатор в hex в шаблоне
// `{"channel":"…","subscribers":1}` и запятая перед следующей.
const infoSize = len(`{"channel":"`) + 2*len(channel.ID{}) + len(`","subscribers":`) +
	len(infoSubscribers) + len(`}`) + len(`,`)

// EncodeChannelInfos — текстовая форма ответа channelStats, тело GET /pub/
// (site/content/docs/compatibility/routes.md §1.4). В выборку попадают только каналы, которые
// одновременно приватные и онлайн. Остальных в массиве нет, признака «не в
// сети» ответ не несёт: так фильтрует convertChannelStatsResponse оригинала
// (connection.js:385-398).
//
// Тело собирается склейкой, а не encoding/json: оба поля порождает сервер
// (hex-идентификатор и литеральная единица), экранировать нечего, а форма
// ответа принадлежит контракту и видна в коде целиком. Буфер заводится сразу
// на все каналы запроса (их не больше limits.max_channels_per_request) и не
// растёт удвоением; выпавшие из выборки каналы оставляют неиспользованный
// запас.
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
