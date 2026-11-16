package tenant

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
)

// Default — с чем строится реестр: режим процесса, пути маршрутов, общие
// параметры арендаторов из [security] и журнал. Ключа подписи среди них нет:
// он у каждого арендатора свой, и арендаторы только явные (ADR-0067).
type Default struct {
	// CloudMode — server.cloud_mode: облачный режим процесса (ADR-0076). Он
	// выбирает правила защиты публикации, которыми реестр проверяет союз
	// источников, и делает предъявленный clientId обязательным к совпадению
	// и при единственном арендаторе.
	CloudMode bool

	// Paths — пути маршрутов работающего процесса: id арендатора не должен
	// совпадать с их началом, иначе префикс /<id>/ не отличить от маршрута
	// (ADR-0078). Нулевое значение — проверяется только резерв путей
	// оригинала.
	Paths config.Paths

	// Algo — алгоритм арендатора без собственного.
	Algo string

	// TestKey — диагностический ключ (FR-53). Общий для всех арендаторов, а не
	// свой у каждого: им подписывают нагрузочный стенд, и к порталу он
	// отношения не имеет (docs/configuration.md §5).
	TestKey Secret

	// Logger — журнал реестра: предупреждения о союзе арендаторов, которые
	// видны только ему (unreachable.go). nil — slog.Default().
	Logger *slog.Logger
}

// snapshot — неизменяемый результат одной загрузки; single заполнен, когда
// арендатор ровно один: тогда без префикса и логина он резолвится при любых
// признаках запроса (docs/compatibility.md §4.4) — кроме облачного режима, где
// предъявленный clientId обязан совпасть (ADR-0076).
type snapshot struct {
	single     *Tenant
	byClientID map[string]*Tenant
	byHost     map[string]*Tenant

	// byID — все арендаторы по id, отключённые тоже: префикс пути называет
	// отключённого так же, как включённого, и получает 4036, а не 404
	// (ADR-0078).
	byID map[string]*Tenant

	// cloud — облачный режим процесса (Default.CloudMode).
	cloud bool

	// logins — в союзе есть basic-арендатор, отключённый тоже: только тогда
	// логин Basic — селектор арендатора (ADR-0075, п. 5). Иначе его не
	// учитывают вовсе, и однопортальная установка за nginx с auth_basic не
	// меняется. В облачном режиме basic-арендаторов не бывает (правила режима
	// в build) — и Authorization там не учитывается.
	logins bool

	// list — весь союз источников в порядке идентификатора. Резолюция им не
	// пользуется вовсе: он нужен перечислению (FR-50), а по картам признаков
	// перечислить нельзя — арендатор без clientId и без hosts не лежит ни в
	// одной из них.
	list []Tenant
}

// Registry — снимок арендаторов из всех источников с резолюцией по признакам
// запроса (resolve.go). Реализует KeyResolver. Resolve работает по атомарно
// подменяемому снимку: фоновая перезагрузка не останавливает обслуживание
// запросов.
type Registry struct {
	def     Default
	sources []Source
	snap    atomic.Pointer[snapshot]
	log     *slog.Logger

	// mu охраняет unreachable — id недостижимых арендаторов, о которых уже
	// предупреждено (unreachable.go): Reload зовут цикл перезагрузки, старт и
	// тесты.
	mu          sync.Mutex
	unreachable map[string]bool
}

func NewRegistry(def Default, sources ...Source) *Registry {
	log := def.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Registry{def: def, sources: sources, log: log}
}

// FromConfig собирает реестр из разобранной конфигурации: [[tenant]] как
// источник, [security] — как общие параметры арендаторов.
func FromConfig(cfg config.Config) *Registry {
	return NewRegistry(DefaultFromConfig(cfg), NewConfigSource(cfg.TenantList))
}

// DefaultFromConfig — режим, пути и общие параметры арендаторов из
// конфигурации. Отдельно от FromConfig потому, что источников у реестра
// бывает и не один: при tenants.source ∈ {sql, both} набор собирает DI-корень,
// а общие параметры обязаны остаться теми же самыми. Пути — итоговые: в
// облачном режиме config уже подставил корневые умолчания.
func DefaultFromConfig(cfg config.Config) Default {
	return Default{
		CloudMode: cfg.Server.CloudMode,
		Paths:     cfg.Paths,
		Algo:      cfg.Security.Algo,
		TestKey:   Secret(cfg.Security.TestKey),
	}
}

// Reload перечитывает все источники и атомарно подменяет снимок; при любой
// ошибке прежний снимок остаётся действующим. Правила отбраковки повторяют
// валидатор конфига (docs/configuration.md §7) — правила id, ключа, префикса
// пути и защиты публикации берутся из него же, — но применяются к союзу всех
// источников: конфиг и БД по отдельности могут быть корректны и всё равно
// конфликтовать между собой (FR-62).
// Пустой союз — тоже отказ (ADR-0067): без арендатора нет ни одного ключа
// подписи, и снимок, отвечающий отказом на каждый запрос, хуже действующего.
//
// Параллельные вызовы безопасны (снимок подменяется атомарно), но порядок
// между ними не определён: действующим остаётся снимок того, кто закончил
// последним. Вызывает одна горутина процесса — и по SIGHUP, и по расписанию
// перечитывания таблицы (FR-57), — и сериализация не нужна.
func (r *Registry) Reload(ctx context.Context) error {
	var loaded []Tenant
	for _, src := range r.sources {
		part, err := src.Load(ctx)
		if err != nil {
			return fmt.Errorf("загрузка арендаторов: %w", err)
		}
		loaded = append(loaded, part...)
	}

	if len(loaded) == 0 {
		return errNoTenants
	}

	snap, err := r.build(loaded)
	if err != nil {
		return err
	}
	r.snap.Store(snap)
	r.warnUnreachable(ctx, snap)
	return nil
}

// errNoTenants — ни один источник не дал арендатора. Выход назван по
// источникам: при tenants.source = "sql" арендаторы файла не читаются, и
// совет объявить [[tenant]] там увёл бы не туда.
var errNoTenants = errors.New("ни один источник не дал арендатора: добавьте строку в таблицу tenants, а при " +
	"tenants.source = \"config\" или \"both\" — [[tenant]] в основной файл конфигурации или в файл арендаторов " +
	"из [tenants] include (tenants.d); без арендатора нет ключа подписи (NFR-18, ADR-0067)")

// build проверяет союз арендаторов и строит каждому Verifier. Идентификаторы
// арендаторов, clientId и хосты в ошибках допустимы — секретами являются
// только ключ и секрет публикации (NFR-22).
func (r *Registry) build(loaded []Tenant) (*snapshot, error) {
	snap := &snapshot{
		byClientID: map[string]*Tenant{},
		byHost:     map[string]*Tenant{},
		byID:       map[string]*Tenant{},
		cloud:      r.def.CloudMode,
	}

	for i := range loaded {
		t := &loaded[i]
		// Арендатор называется по id, а без id — причиной: номер в союзе
		// источников оператору ничего не говорит (ADR-0066).
		if t.ID == "" {
			return nil, errors.New("у арендатора не задан id (FR-43)")
		}
		if err := config.CheckTenantID(t.ID); err != nil {
			return nil, fmt.Errorf("арендатор %q: %w (FR-43)", t.ID, err)
		}
		// Строки таблицы валидатор не видит: путь вида /<id>/… не должен
		// совпасть с маршрутом и при арендаторе из БД (ADR-0078).
		if err := config.CheckPrefixID(t.ID, r.def.Paths); err != nil {
			return nil, fmt.Errorf("арендатор %q: %w", t.ID, err)
		}
		if snap.byID[t.ID] != nil {
			return nil, fmt.Errorf("арендатор %q объявлен дважды: нарушает изоляцию по tenant_id (FR-43)", t.ID)
		}
		snap.byID[t.ID] = t
		// Текст отказа ключа не цитирует: секретом является только он (NFR-22).
		if err := config.CheckSigningKey(string(t.Key)); err != nil {
			return nil, fmt.Errorf("арендатор %q: %w (ADR-0006)", t.ID, err)
		}

		if t.Algo == "" {
			t.Algo = r.def.Algo
		}
		v, err := channel.NewVerifier(t.Algo, t.Key.Bytes())
		if err != nil {
			return nil, fmt.Errorf("арендатор %q: %w", t.ID, err)
		}
		// Диагностический ключ достаётся каждому арендатору: он общий и живёт
		// в [security], а не в записи портала (FR-53).
		t.verifier = v.WithTestKey(r.def.TestKey.Bytes())
		// Подпись публикации облачного арендатора сверяет тот же ключ без
		// диагностического: общий test_key открывал бы публикацию в любого
		// облачного арендатора (ADR-0076, п. 6).
		if r.def.CloudMode {
			t.publisher = v
		}

		if t.ClientID != "" {
			if prev := snap.byClientID[t.ClientID]; prev != nil {
				return nil, fmt.Errorf("clientId %q объявлен и у арендатора %q, и у %q (FR-41)", t.ClientID, prev.ID, t.ID)
			}
			snap.byClientID[t.ClientID] = t
		}
		for _, h := range t.Hosts {
			if strings.TrimSpace(h) == "" {
				return nil, fmt.Errorf("арендатор %q: пустая запись в hosts", t.ID)
			}
			lower := strings.ToLower(h)
			if prev := snap.byHost[lower]; prev != nil {
				return nil, fmt.Errorf("хост %q объявлен и у арендатора %q, и у %q (FR-41)", h, prev.ID, t.ID)
			}
			snap.byHost[lower] = t
		}
	}

	if err := r.checkPublishAuth(loaded, snap); err != nil {
		return nil, err
	}

	if len(loaded) == 1 {
		snap.single = &loaded[0]
	}
	// Список сортируется копией: указатели снимка смотрят в loaded, и
	// перестановка его элементов увела бы резолюцию к чужому арендатору.
	snap.list = slices.Clone(loaded)
	slices.SortFunc(snap.list, func(a, b Tenant) int { return strings.Compare(a.ID, b.ID) })
	return snap, nil
}

// All — весь союз источников в порядке идентификатора: список арендаторов
// подкоманды inspect (FR-50). Отдаёт копии, а не указатели снимка: у читателя
// нет причин править действующий арендатор, а у правки не было бы ни
// блокировки, ни срока жизни.
func (r *Registry) All() []Tenant {
	snap := r.snap.Load()
	if snap == nil {
		return nil
	}
	// Копия поэлементная: срез Hosts у элемента — тот же массив, на который
	// смотрит действующий арендатор резолюции, и правка его у читателя
	// переписала бы хосты живого арендатора.
	all := slices.Clone(snap.list)
	for i := range all {
		all[i].Hosts = slices.Clone(all[i].Hosts)
	}
	return all
}
