package protocol

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/protocol/pb"
)

var issueSecond = time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC).Unix()

func TestIssueRangeGivesConsecutiveIDsOfOneSecond(t *testing.T) {
	ids, err := IssueRange(issueSecond, 41, 3)

	require.NoErrorf(t, err, "партия в пределах счётчика обязана выдаваться")
	require.Lenf(t, ids, 3, "партия из трёх получает три mid")
	for i, id := range ids {
		assert.Equalf(t, uint64(41+i), id.Counter(), "счётчик %d-го mid партии", i)
		assert.Equalf(t, issueSecond, id.Created().Unix(), "вся партия — в одной секунде: %s", id)
	}
	assert.Negativef(t, ids[0].Compare(ids[2]), "mid партии растут в её порядке: %s, %s", ids[0], ids[2])
}

func TestIssueRangeRefusesCounterBeyondSixteenDigits(t *testing.T) {
	ids, err := IssueRange(issueSecond, 9999999999999998, 2)
	require.NoErrorf(t, err, "партия до последнего представимого значения обязана выдаваться")
	assert.Equalf(t, uint64(9999999999999999), ids[1].Counter(), "последнее значение — шестнадцать девяток")

	_, err = IssueRange(issueSecond, 9999999999999998, 3)
	require.ErrorIsf(t, err, ErrCounterExhausted, "партия, не помещающаяся в разряды, обязана отказать: %v", err)
	assert.ErrorContainsf(t, err, "10000000000000000", "отказ называет вышедшее за разряд значение: %v", err)
}

func TestIssueRangeRefusesCorruptedCounter(t *testing.T) {
	for _, first := range []int64{0, -5} {
		_, err := IssueRange(issueSecond, first, 1)
		require.ErrorIsf(t, err, ErrCounterCorrupted, "первое значение %d — испорченный счётчик: %v", first, err)
	}
	_, err := IssueRange(issueSecond, 1, 0)
	assert.Errorf(t, err, "пустая партия mid не получает")
}

func TestEncodeIssuedCarriesIDAndSecondsOfMid(t *testing.T) {
	ids, err := IssueRange(issueSecond, 7, 1)
	require.NoError(t, err)
	src := &pb.OutgoingMessage{Body: `{"n":1}`, Expiry: 86400, Sender: &pb.Sender{Type: pb.SenderType_BACKEND}}

	raw, err := EncodeIssued(ids[0], src, 3600)
	require.NoErrorf(t, err, "сообщение обязано кодироваться")

	var got pb.OutgoingMessage
	require.NoError(t, proto.Unmarshal(raw, &got))
	assert.Equalf(t, ids[0].Bytes(), got.GetId(), "id — выданный mid")
	assert.Equalf(t, uint32(issueSecond), got.GetCreated(), "created — секунды mid")
	assert.Equalf(t, uint32(3600), got.GetExpiry(), "expiry — переданный, уже ограниченный срок")
	assert.Equalf(t, `{"n":1}`, got.GetBody(), "тело — как есть")
	assert.Equalf(t, pb.SenderType_BACKEND, got.GetSender().GetType(), "отправитель — как есть")
	assert.Emptyf(t, src.GetId(), "исходное сообщение не меняется")
	assert.Equalf(t, uint32(86400), src.GetExpiry(), "исходный срок не меняется")

	_, err = EncodeIssued(ids[0], &pb.OutgoingMessage{Body: "\xff"}, 60)
	assert.Errorf(t, err, "тело не в UTF-8 protobuf не кодирует — это ядовитое сообщение партии")
}
