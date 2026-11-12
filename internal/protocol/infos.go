package protocol

import (
	"encoding/hex"
	"strings"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
)

// infoSubscribers — значение поля subscribers. Единица здесь захардкожена и у
// оригинала (connection.js:393): реального счётчика подписчиков нет ни у него,
// ни у нас, и воспроизводится именно заглушка (FR-52).
const infoSubscribers = "1"

// infoSize — запись одного канала в ответе: идентификатор в hex в шаблоне
// `{"channel":"…","subscribers":1}` и запятая перед следующей.
const infoSize = len(`{"channel":"`) + 2*len(channel.ID{}) + len(`","subscribers":`) +
	len(infoSubscribers) + len(`}`) + len(`,`)

// EncodeChannelInfos — текстовая форма ответа channelStats: то, чем отвечает
// GET /pub/ (docs/compatibility.md §1.4). В выборку попадают только каналы,
// которые одновременно приватные и онлайн; остальные исчезают из массива
// вовсе, а не приходят с признаком «не в сети», — так фильтрует
// convertChannelStatsResponse оригинала (connection.js:385-398).
//
// Тело собирается склейкой, а не encoding/json: полей два, оба порождаются
// сервером — hex-идентификатор и литеральная единица, — экранировать здесь
// нечего, а форма ответа принадлежит контракту и обязана быть видна в коде
// целиком. Буфер заводится сразу на все каналы запроса — до ста
// (max_channels_per_request), — а не растёт удвоением (СК-202); каналы,
// выпавшие из выборки, оставляют лишь неиспользованный запас.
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
