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

type Default struct {
	CloudMode bool

	// Paths: при нулевом значении проверяются только пути оригинала.
	Paths config.Paths

	Algo string

	TestKey Secret

	// Logger: nil означает slog.Default().
	Logger *slog.Logger
}

type snapshot struct {
	single     *Tenant
	byClientID map[string]*Tenant
	byHost     map[string]*Tenant

	byID map[string]*Tenant

	cloud bool

	logins bool

	list []Tenant
}

type Registry struct {
	def     Default
	sources []Source
	snap    atomic.Pointer[snapshot]
	log     *slog.Logger

	// mu охраняет warned.
	mu     sync.Mutex
	warned map[string]bool
}

func NewRegistry(def Default, sources ...Source) *Registry {
	log := def.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Registry{def: def, sources: sources, log: log}
}

func FromConfig(cfg config.Config) *Registry {
	return NewRegistry(DefaultFromConfig(cfg), NewConfigSource(cfg.TenantList))
}

func DefaultFromConfig(cfg config.Config) Default {
	return Default{
		CloudMode: cfg.Server.CloudMode,
		Paths:     cfg.Paths,
		Algo:      cfg.Security.Algo,
		TestKey:   Secret(cfg.Security.TestKey),
	}
}

// Reload при ошибке сохраняет предыдущий снимок.
// При параллельных вызовах действует последний сохранённый снимок.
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
	r.warnReach(ctx, snap)
	return nil
}

var errNoTenants = errors.New("ни один источник не дал арендатора: добавьте строку в таблицу tenants, а при " +
	"tenants.source = \"config\" или \"both\" — [[tenant]] в основной файл конфигурации или в файл арендаторов " +
	"из [tenants] include (tenants.d); без арендатора нет ключа подписи (NFR-18, ADR-0067)")

func (r *Registry) build(loaded []Tenant) (*snapshot, error) {
	snap := &snapshot{
		byClientID: map[string]*Tenant{},
		byHost:     map[string]*Tenant{},
		byID:       map[string]*Tenant{},
		cloud:      r.def.CloudMode,
	}

	for i := range loaded {
		t := &loaded[i]
		if t.ID == "" {
			return nil, errors.New("у арендатора не задан id (FR-43)")
		}
		if err := config.CheckTenantID(t.ID); err != nil {
			return nil, fmt.Errorf("арендатор %q: %w (FR-43)", t.ID, err)
		}
		if err := config.CheckPrefixID(t.ID, r.def.Paths); err != nil {
			return nil, fmt.Errorf("арендатор %q: %w", t.ID, err)
		}
		if snap.byID[t.ID] != nil {
			return nil, fmt.Errorf("арендатор %q объявлен дважды: нарушает изоляцию по tenant_id (FR-43)", t.ID)
		}
		snap.byID[t.ID] = t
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
		t.verifier = v.WithTestKey(r.def.TestKey.Bytes())
		// Общий test_key не должен разрешать публикацию любому арендатору.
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
	// перестановка его элементов подменила бы арендатора под указателями карт.
	snap.list = slices.Clone(loaded)
	slices.SortFunc(snap.list, func(a, b Tenant) int { return strings.Compare(a.ID, b.ID) })
	return snap, nil
}

func (r *Registry) All() []Tenant {
	snap := r.snap.Load()
	if snap == nil {
		return nil
	}
	// Hosts тоже копируется: его массив принадлежит действующему снимку.
	all := slices.Clone(snap.list)
	for i := range all {
		all[i].Hosts = slices.Clone(all[i].Hosts)
	}
	return all
}
