package protocol

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol/pb"
)

func statsOf(t *testing.T, hexID string, private, online bool) *pb.ChannelStats {
	t.Helper()
	raw, err := hex.DecodeString(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан быть hex", hexID)
	return &pb.ChannelStats{Id: raw, IsPrivate: private, IsOnline: online}
}

const (
	privOne = "aa000000000000000000000000000001"
	privTwo = "bb000000000000000000000000000002"
	pubOne  = "cc000000000000000000000000000003"
)

func TestChannelInfosRepeatContractShape(t *testing.T) {
	got := EncodeChannelInfos([]*pb.ChannelStats{statsOf(t, privOne, true, true)})

	require.Equalf(t, `{"infos":[{"channel":"aa000000000000000000000000000001","subscribers":1}]}`, got,
		"тело GET /pub/ обязано совпадать с контрактом байт в байт")
}

func TestChannelInfosKeepOnlyPrivateAndOnline(t *testing.T) {
	got := EncodeChannelInfos([]*pb.ChannelStats{
		statsOf(t, privOne, true, true),
		statsOf(t, privTwo, true, false),
		statsOf(t, pubOne, false, true),
	})

	require.Equalf(t, `{"infos":[{"channel":"aa000000000000000000000000000001","subscribers":1}]}`, got,
		"офлайн-канал и публичный канал в выдачу попадать не должны")
}

func TestChannelInfosFilterDoesNotStopAtFirstSkip(t *testing.T) {
	got := EncodeChannelInfos([]*pb.ChannelStats{
		statsOf(t, privTwo, true, false),
		statsOf(t, privOne, true, true),
	})

	require.Equalf(t, `{"infos":[{"channel":"aa000000000000000000000000000001","subscribers":1}]}`, got,
		"онлайн-канал после офлайн обязан попасть в ответ")
}

func TestChannelInfosKeepRequestOrder(t *testing.T) {
	got := EncodeChannelInfos([]*pb.ChannelStats{
		statsOf(t, privTwo, true, true),
		statsOf(t, privOne, true, true),
	})

	require.Equalf(t,
		`{"infos":[{"channel":"bb000000000000000000000000000002","subscribers":1},`+
			`{"channel":"aa000000000000000000000000000001","subscribers":1}]}`, got,
		"порядок каналов в ответе обязан повторять порядок запроса")
}

func TestChannelInfosEmptyIsEmptyArray(t *testing.T) {
	require.Equalf(t, `{"infos":[]}`, EncodeChannelInfos(nil),
		"пустая выборка обязана быть пустым массивом, а не null")
}

func TestChannelInfosAllocateTheBodyOnce(t *testing.T) {
	channels := make([]*pb.ChannelStats, 100)
	for i := range channels {
		channels[i] = statsOf(t, privOne, true, true)
	}
	want := EncodeChannelInfos(channels)

	var got string
	allocs := testing.AllocsPerRun(20, func() { got = EncodeChannelInfos(channels) })

	require.Equalf(t, want, got, "ответ не зависит от числа прогонов")
	require.InDeltaf(t, 1.0, allocs, 0, "ответ о %d каналах (%d байт) обязан собираться одним выделением, выделений %.0f",
		len(channels), len(got), allocs)
}
