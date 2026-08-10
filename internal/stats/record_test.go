package stats

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/push"
)

// contractRecord — запись стенда из docs/compatibility.md §9.2 плюс наше
// аддитивное поле version (NFR-30). Значения выписаны руками: сгенерированной
// структурой сгенерированную структуру не проверяют.
const contractRecord = `[{"pid":84213,"date":1785961400123,` +
	`"processUniqueId":"push-node-3-84213-9f2c7a1b","channels":128,` +
	`"limits":{"maxPayload":1048576,"maxConnPerChannel":100,` +
	`"maxMessagesPerRequest":100,"maxChannelsPerRequest":100,"maxRequestsPerSecond":0},` +
	`"clusterMode":true,"websockets":96,"pollings":32,` +
	`"daily":{"requests":{},"messages":{"unknown":4}},"version":"1.2.3"}]`

func contractStats() push.ProcessStats {
	return push.ProcessStats{
		UID:         "push-node-3-84213-9f2c7a1b",
		PID:         84213,
		At:          time.UnixMilli(1785961400123),
		Version:     "1.2.3",
		Channels:    128,
		Websockets:  96,
		Pollings:    32,
		ClusterMode: true,
		Limits: push.StatsLimits{
			MaxPayload:            1048576,
			MaxConnPerChannel:     100,
			MaxMessagesPerRequest: 100,
			MaxChannelsPerRequest: 100,
		},
		Daily: push.DailyStats{
			Requests: map[string]int64{},
			Messages: map[string]int64{"unknown": 4},
		},
	}
}

// Форма записи принадлежит внешнему контракту: имена в camelCase, порядок
// полей и вложенность — как у оригинала (docs/compatibility.md §9.2).
func TestRecordRepeatsContractShapeByteForByte(t *testing.T) {
	got, err := encode([]push.ProcessStats{contractStats()})
	require.NoErrorf(t, err, "запись стенда обязана кодироваться")
	require.Equalf(t, contractRecord, got, "форма записи /server-stat/ обязана совпадать с контрактом байт в байт")
}

// Незаполненные суточные счётчики уходят пустым объектом, а не null: стенд
// отвечает "daily":{"requests":{},"messages":{}} даже на свежем процессе.
func TestRecordEmptyDailyIsEmptyObject(t *testing.T) {
	s := contractStats()
	s.Daily = push.DailyStats{}

	got, err := encode([]push.ProcessStats{s})
	require.NoErrorf(t, err, "запись без суточных счётчиков обязана кодироваться")
	require.Containsf(t, got, `"daily":{"requests":{},"messages":{}}`,
		"пустые счётчики обязаны быть пустыми объектами, а не null")
}

// Ответ — всегда массив: по одной записи на живой процесс (FR-40).
func TestRecordKeepsOneEntryPerProcess(t *testing.T) {
	first := contractStats()
	second := contractStats()
	second.UID = "push-node-4-90001-1a2b3c4d"
	second.PID = 90001

	got, err := encode([]push.ProcessStats{first, second})
	require.NoErrorf(t, err, "две записи обязаны кодироваться")
	require.Containsf(t, got, `"processUniqueId":"push-node-3-84213-9f2c7a1b"`, "первая запись обязана быть в ответе")
	require.Containsf(t, got, `"processUniqueId":"push-node-4-90001-1a2b3c4d"`, "вторая запись обязана быть в ответе")
	require.Equalf(t, 2, countRecords(got), "в ответе обязано быть ровно две записи")
}

// Живых процессов не осталось — ответ пустой массив, а не null и не пустое
// тело: клиент разбирает его как JSON.
func TestRecordEmptyListIsEmptyArray(t *testing.T) {
	got, err := encode(nil)
	require.NoErrorf(t, err, "пустой список обязан кодироваться")
	require.Equalf(t, "[]", got, "пустой список процессов обязан быть пустым массивом")
}

func countRecords(json string) int {
	count := 0
	for i := 0; i+4 < len(json); i++ {
		if json[i:i+5] == `"pid"` {
			count++
		}
	}
	return count
}
