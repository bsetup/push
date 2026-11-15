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
	"unicode/utf8"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
)

// Default — с чем строится реестр: общие параметры арендаторов из [security]
// и журнал. Ключа подписи среди них нет: он у каждого арендатора свой, и
// арендаторы только явные (ADR-0067).
type Default struct {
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
// арендатор ровно один: тогда он резолвится при любых признаках запроса и
// коды 4025/4036 не возникают вовсе (docs/compatibility.md §4.4).
type snapshot struct {
	single     *Tenant
	byClientID map[string]*Tenant
	byHost     map[string]*Tenant

	// list — весь союз источников в порядке идентификатора. Резолюция им не
	// пользуется вовсе: он нужен перечислению (FR-50), а по картам признаков
	// перечислить нельзя — арендатор без clientId и без hosts не лежит ни в
	// одной из них.
	list []Tenant
}

// Registry — снимок арендаторов из всех источников с резолюцией по clientId и
// Host. Реализует KeyResolver. Resolve работает по атомарно подменяемому
// снимку: фоновая перезагрузка не останавливает обслуживание запросов.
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

// DefaultFromConfig — общие параметры арендаторов из конфигурации. Отдельно
// от FromConfig потому, что источников у реестра бывает и не один: при
// tenants.source ∈ {sql, both} набор собирает DI-корень, а общие параметры
// обязаны остаться теми же самыми.
func DefaultFromConfig(cfg config.Config) Default {
	return Default{
		Algo:    cfg.Security.Algo,
		TestKey: Secret(cfg.Security.TestKey),
	}
}

// Reload перечитывает все источники и атомарно подменяет снимок; при любой
// ошибке прежний снимок остаётся действующим. Правила отбраковки повторяют
// валидатор конфига (docs/configuration.md §7) — правила id и ключа берутся из
// него же, — но применяются к союзу всех источников: конфиг и БД по
// отдельности могут быть корректны и всё равно конфликтовать между собой.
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
// арендаторов, clientId и хосты в ошибках допустимы — секретом является
// только ключ (NFR-22).
func (r *Registry) build(loaded []Tenant) (*snapshot, error) {
	snap := &snapshot{byClientID: map[string]*Tenant{}, byHost: map[string]*Tenant{}}
	seen := map[string]bool{}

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
		if seen[t.ID] {
			return nil, fmt.Errorf("арендатор %q объявлен дважды: нарушает изоляцию по tenant_id (FR-43)", t.ID)
		}
		seen[t.ID] = true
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

// Resolve определяет арендатора запроса: clientId из query, иначе заголовок
// Host (без учёта регистра — имена доменов регистронезависимы), иначе —
// единственный арендатор (FR-41, FR-42). Предъявленный, но неизвестный или
// отключённый идентификатор — ErrUnknownTenant (4036); отсутствие признаков
// при нескольких арендаторах — ErrTenantRequired (4025). Неизвестный clientId
// не откатывается на Host: предъявленный признак либо сработал, либо отказ.
//
// Арендатор принадлежит действующему снимку и общий для всех запросов: читать
// его можно, менять — нет. Текст отказа цитирует clientId не длиннее
// maxQuotedClientID байт: идентификатор присылает клиент, и запись об отказе
// иначе росла бы с запросом до max_header_bytes.
func (r *Registry) Resolve(_ context.Context, clientID, host string) (*Tenant, error) {
	snap := r.snap.Load()
	if snap == nil {
		return nil, errors.New("реестр арендаторов не загружен: Reload не вызывался или не проходил")
	}

	if t := snap.single; t != nil {
		if !t.Enabled {
			return nil, fmt.Errorf("%w: единственный арендатор %q отключён", ErrUnknownTenant, t.ID)
		}
		return t, nil
	}
	if clientID != "" {
		if t := snap.byClientID[clientID]; t != nil && t.Enabled {
			return t, nil
		}
		return nil, fmt.Errorf(
			"%w: clientId %q не принадлежит ни одному включённому арендатору",
			ErrUnknownTenant,
			clipClientID(clientID),
		)
	}
	if host != "" {
		if t := snap.byHost[strings.ToLower(host)]; t != nil {
			if !t.Enabled {
				return nil, fmt.Errorf("%w: арендатор хоста %q отключён", ErrUnknownTenant, host)
			}
			return t, nil
		}
	}
	return nil, ErrTenantRequired
}

// maxQuotedClientID — сколько байт clientId попадает в текст отказа 4036.
// Тот же предел, что у пути запроса в записях транспорта (maxLoggedPath).
const maxQuotedClientID = 256

// clipClientID обрезает идентификатор до maxQuotedClientID байт по границе
// руны: оборванный посреди символа хвост печатался бы мусорным `\xd0`. Усечённое
// значение помечено многоточием, чтобы читавший запись не принял его за
// настоящий идентификатор.
func clipClientID(id string) string {
	if len(id) <= maxQuotedClientID {
		return id
	}
	cut := maxQuotedClientID
	for cut > 0 && !utf8.RuneStart(id[cut]) {
		cut--
	}
	return id[:cut] + "…"
}
