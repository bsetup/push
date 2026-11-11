package push

import (
	"context"
	"time"

	"bsetup-push/internal/channel"
)

// Presence — метки присутствия каналов и реестр живых процессов
// (docs/architecture.md §3). Метка отвечает на единственный вопрос: висит ли
// прямо сейчас хоть одно соединение на этом канале — где угодно в кластере, а
// не только на этом процессе. Отсюда и порт: локальный реестр соединений
// (internal/hub) знает лишь про свои сокеты.
//
// В отличие от Store, где приватное и публичное пространства индекса
// независимы, здесь они лишь два ключа одной и той же метки: Touch помечает
// обе части канала подписки, Online спрашивает ту, которую назвал вызывающий.
type Presence interface {
	// Touch ставит или продлевает метки присутствия по всем каналам
	// соединения — а не только по первому, как делал оригинал
	// (ADR-0009, FR-39). Срок жизни метки — online_ttl + online_delta:
	// надбавка нужна потому, что метка обновляется по pong с периодом ровно
	// online_ttl и без запаса истекала бы точно между обновлениями (FR-33).
	Touch(ctx context.Context, tenant string, rcpt []channel.Ref) error

	// Online отвечает по каждому запрошенному каналу в том же порядке, в каком
	// они пришли: ответ команды channelStats сохраняет порядок запроса
	// (docs/compatibility.md §7.2). Недоступность драйвера — это ошибка, а не
	// «все офлайн»: решение, чем ответить клиенту, принимает ядро.
	Online(ctx context.Context, tenant string, rcpt []channel.Ref) ([]bool, error)

	// PublishStats публикует запись этого процесса. Записи живут тот же срок,
	// что и метки присутствия: процесс, переставший публиковаться, считается
	// мёртвым и из выдачи исчезает (FR-40). Карты s.Daily передаются драйверу
	// во владение: вызывающий после вызова их не меняет (stats.Counters.Daily
	// отдаёт свежую копию на каждую публикацию). Драйвер, хранящий запись в
	// памяти процесса, всё же держит свою копию (СК-342).
	PublishStats(ctx context.Context, s ProcessStats) error

	// Processes отдаёт записи всех живых процессов — по одной на процесс, а не
	// на слушатель (docs/compatibility.md §9.2). Мёртвые вычищаются на чтении,
	// не дожидаясь перезапуска читающего. Карты Daily отданных записей
	// принадлежат читающему: драйвер их больше не трогает и другому читателю
	// не отдаёт.
	Processes(ctx context.Context) ([]ProcessStats, error)

	// RemoveStats снимает запись процесса uid: так штатно остановленный
	// процесс уходит из выдачи сразу, а не через online_ttl + online_delta
	// (П6-17). Записи нет — не отказ.
	RemoveStats(ctx context.Context, uid string) error
}

// ProcessStats — запись одного процесса в реестре присутствия: то, из чего
// собирается ответ GET /server-stat/ (docs/compatibility.md §9.2). Структура
// объявлена здесь, а не в internal/stats, потому что через порт Presence её
// переносят драйверы: тип обязан быть виден и потребителю, и реализации.
// Счётчиками её наполняет шаг 12, порт же обязан донести запись целиком —
// иначе драйверы пришлось бы переписывать под каждое новое поле.
type ProcessStats struct {
	// UID — <hostname>-<pid>-<nonce>, идентификатор процесса (ADR-0019).
	UID string
	// PID — идентификатор процесса в системе.
	PID int
	// At — время последней публикации записи; по нему вычищаются мёртвые.
	At time.Time
	// Version — версия сборки процесса (NFR-30). Поля с таким смыслом у
	// оригинала нет вовсе: в смешанном парке процессов разных версий узнать,
	// кто из них какой, иначе неоткуда (docs/compatibility.md §9.2).
	Version string
	// Channels — число каналов с локальными подписчиками (hub.Channels).
	Channels int
	// Websockets и Pollings — активные соединения каждого транспорта.
	Websockets int
	Pollings   int
	// ClusterMode — эффективный Bus не local.
	ClusterMode bool
	// Limits — действующие лимиты процесса, в выдаче отдаются как есть.
	Limits StatsLimits
	// Daily — счётчики за текущие сутки.
	Daily DailyStats
}

// StatsLimits — лимиты в том составе, в каком их видит клиент
// (docs/compatibility.md §9.2). Это не config.Limits: там лимиты хранилища и
// присутствия, которых в выдаче нет, а здесь — ровно пять полей контракта.
type StatsLimits struct {
	MaxPayload            int
	MaxConnPerChannel     int
	MaxMessagesPerRequest int
	MaxChannelsPerRequest int
	MaxRequestsPerSecond  int
}

// DailyStats — счётчики суток: запросы по имени команды и сообщения по полю
// IncomingMessage.type («unknown», если поле не заполнено).
type DailyStats struct {
	Requests map[string]int64
	Messages map[string]int64
}
