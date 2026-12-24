package push

import (
	"context"
	"time"

	"bsetup-push/internal/channel"
)

// Presence — метки присутствия каналов и реестр живых процессов
// (site/content/docs/architecture/state.md §3). Метка отвечает на единственный вопрос: висит ли
// прямо сейчас хоть одно соединение на этом канале — где угодно в кластере, а
// не только на этом процессе. Отсюда и порт: локальный реестр соединений
// (internal/hub) знает лишь про свои сокеты.
//
// В отличие от Store, где приватное и публичное пространства индекса
// независимы, здесь они лишь два ключа одной и той же метки: Touch помечает
// обе части канала подписки, Online спрашивает ту, которую назвал вызывающий.
type Presence interface {
	// Touch ставит или продлевает метки присутствия по всем каналам
	// соединения, а не только по первому, как оригинал (ADR-0009, FR-39).
	// Срок жизни метки — online_ttl + online_delta (FR-33). Продлевают её
	// подписка, в том числе каждый опрос long-polling, и pong на ping, период
	// которого не длиннее online_ttl (transport.defaultPingInterval,
	// ADR-0079). Надбавка online_delta — запас на задержку продления.
	Touch(ctx context.Context, tenant string, rcpt []channel.Ref) error

	// Online отвечает по каждому запрошенному каналу в том же порядке, в каком
	// они пришли: ответ команды channelStats сохраняет порядок запроса
	// (site/content/docs/compatibility/formats.md §7.2). Недоступность драйвера — это ошибка, а не
	// «все офлайн»: решение, чем ответить клиенту, принимает ядро.
	Online(ctx context.Context, tenant string, rcpt []channel.Ref) ([]bool, error)

	// PublishStats публикует запись этого процесса. Записи живут тот же срок,
	// что и метки присутствия: процесс, переставший публиковаться, считается
	// мёртвым и из выдачи исчезает (FR-40).
	PublishStats(ctx context.Context, s ProcessStats) error

	// Processes отдаёт записи всех живых процессов — по одной на процесс, а не
	// на слушатель (FR-40). Мёртвые вычищаются на чтении, не дожидаясь
	// перезапуска читающего. Читают реестр восстановление шины (peers.go,
	// ADR-0044) и inspect -processes.
	Processes(ctx context.Context) ([]ProcessStats, error)

	// RemoveStats снимает запись процесса uid: так штатно остановленный
	// процесс уходит из выдачи сразу, а не через online_ttl + online_delta.
	// Записи нет — не отказ.
	RemoveStats(ctx context.Context, uid string) error
}

// ProcessStats — запись одного процесса в реестре процессов: личность и
// живость процесса для восстановления шины (ADR-0044) и то, что печатает
// inspect -processes. Структура объявлена здесь, а не в internal/stats, потому
// что через порт Presence её переносят драйверы: тип обязан быть виден и
// потребителю, и реализации. Наполняет её internal/stats, порт же обязан
// донести запись целиком — иначе драйверы пришлось бы переписывать под каждое
// новое поле.
type ProcessStats struct {
	// UID — <hostname>-<pid>-<nonce>, идентификатор процесса (ADR-0019).
	UID string
	// PID — идентификатор процесса в системе.
	PID int
	// At — время последней публикации записи; по нему вычищаются мёртвые.
	At time.Time
	// Version — версия сборки процесса (NFR-30): в смешанном парке процессов
	// разных версий узнать, кто из них какой, иначе неоткуда.
	Version string
	// Channels — число каналов с локальными подписчиками (hub.Channels).
	Channels int
	// Websockets и Pollings — активные соединения каждого транспорта.
	Websockets int
	Pollings   int
	// ClusterMode — эффективный Bus не local.
	ClusterMode bool
}
