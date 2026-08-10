package stats

import (
	"encoding/json"
	"fmt"

	"bsetup-push/internal/push"
)

// Запись ответа GET /server-stat/ — внешний контракт до последнего байта
// (docs/compatibility.md §9.2): имена в camelCase, порядок полей и вложенность
// как у оригинала. Отсюда и отдельные типы вместо тегов прямо на
// push.ProcessStats: у той же структуры есть второе представление в JSON —
// внутреннее, которым драйверы присутствия переносят запись между процессами, и
// склеивать их в одно означало бы, что правка внутреннего формата меняет байты
// контракта.
//
// Поле version — наше, аддитивное (NFR-30): у оригинала его нет, и стоит оно
// последним, чтобы общая часть записи совпадала с ним поле в поле.
type record struct {
	PID             int          `json:"pid"`
	Date            int64        `json:"date"`
	ProcessUniqueID string       `json:"processUniqueId"`
	Channels        int          `json:"channels"`
	Limits          recordLimits `json:"limits"`
	ClusterMode     bool         `json:"clusterMode"`
	Websockets      int          `json:"websockets"`
	Pollings        int          `json:"pollings"`
	Daily           recordDaily  `json:"daily"`
	Version         string       `json:"version"`
}

// recordLimits — пять полей лимитов ровно в том порядке, в каком их отдаёт
// оригинал (§9.1).
type recordLimits struct {
	MaxPayload            int `json:"maxPayload"`
	MaxConnPerChannel     int `json:"maxConnPerChannel"`
	MaxMessagesPerRequest int `json:"maxMessagesPerRequest"`
	MaxChannelsPerRequest int `json:"maxChannelsPerRequest"`
	MaxRequestsPerSecond  int `json:"maxRequestsPerSecond"`
}

type recordDaily struct {
	Requests map[string]int64 `json:"requests"`
	Messages map[string]int64 `json:"messages"`
}

// encode собирает тело ответа: массив записей, по одной на живой процесс.
// Пустой список даёт «[]», а не «null» и не пустое тело: клиент разбирает
// ответ как JSON независимо от того, остался ли в кластере хоть кто-то.
func encode(list []push.ProcessStats) (string, error) {
	out := make([]record, 0, len(list))
	for _, s := range list {
		out = append(out, recordOf(s))
	}

	body, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("кодирование статистики процессов: %w", err)
	}
	return string(body), nil
}

func recordOf(s push.ProcessStats) record {
	return record{
		PID: s.PID,
		// Миллисекунды: поле date оригинала — это Date.now() (§9.2).
		Date:            s.At.UnixMilli(),
		ProcessUniqueID: s.UID,
		Channels:        s.Channels,
		Limits: recordLimits{
			MaxPayload:            s.Limits.MaxPayload,
			MaxConnPerChannel:     s.Limits.MaxConnPerChannel,
			MaxMessagesPerRequest: s.Limits.MaxMessagesPerRequest,
			MaxChannelsPerRequest: s.Limits.MaxChannelsPerRequest,
			MaxRequestsPerSecond:  s.Limits.MaxRequestsPerSecond,
		},
		ClusterMode: s.ClusterMode,
		Websockets:  s.Websockets,
		Pollings:    s.Pollings,
		Daily: recordDaily{
			Requests: counts(s.Daily.Requests),
			Messages: counts(s.Daily.Messages),
		},
		Version: s.Version,
	}
}

// counts подставляет пустую карту вместо незаполненной: стенд отвечает
// "daily":{"requests":{},"messages":{}} даже на свежем процессе, а nil дал бы
// null (§9.2).
func counts(src map[string]int64) map[string]int64 {
	if src == nil {
		return map[string]int64{}
	}
	return src
}
