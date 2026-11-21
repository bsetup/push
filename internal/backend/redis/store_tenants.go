package redis

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// Реестр арендаторов сборщика мусора (ADR-0082) — ZSET <префикс>:{gc}:tenants:
// член — арендатор, ранг — время его последней отметки в мс по часам
// драйвера. Реестры тел и индексов лежат в слоте арендатора (keys.go), и
// сборщику нужен список арендаторов. Поиск ключей по образцу обходил бы всё
// пространство ключей (ADR-0025), а список из конфигурации не знает
// арендаторов, убранных из неё, хотя их история ещё лежит. Поэтому
// арендатора отмечает запись: Commit — до скрипта партии, не реже раза в
// enlistInterval, отдельной командой: слот у реестра свой, и скрипт партии
// его ключа тронуть не может.
//
// Сборщик обходит всех отмеченных и вычёркивает тех, чья отметка старше
// срока реестров и интервала отметки. Процесс, отметивший арендатора, пишет
// без новой отметки не дольше enlistInterval, а всё записанное живёт не
// дольше registryTTL, поэтому к вычёркиванию срок истории арендатора истёк
// целиком. Ранг не убывает (ZADD GT): процесс с отстающими часами не
// состарит отметку соседа.

// enlistInterval — как часто процесс подтверждает отметку арендатора, который
// пишет. Чаще — лишний круг до Redis на партию, реже — дольше живёт в реестре
// арендатор, переставший писать.
const enlistInterval = time.Minute

// tenantsKey — реестр арендаторов сборщика мусора.
func (s *Store) tenantsKey() string { return s.prefix + ":{gc}:tenants" }

// enlist отмечает арендатора в реестре сборщика, если этот процесс не
// отмечал его последние enlistInterval. Своя операция со своим сроком: срок
// скрипта партии она не расходует. Отказ не отменяет партию — её реестры
// всё равно получат срок (registryTTL), — а пишется в журнал; повтор — через
// enlistInterval, чтобы Redis, отвечающий на отметку сроком операции, не
// удваивал срок каждой партии.
func (s *Store) enlist(ctx context.Context, tenant string) {
	if s.refusal() != nil {
		return
	}
	now := s.now()
	if !s.enlistDue(tenant, now) {
		return
	}
	ctx, cancel := s.pool.op(ctx)
	defer cancel()
	key := s.tenantsKey()
	_, err := s.client.Pipelined(ctx, func(p goredis.Pipeliner) error {
		p.ZAddGT(ctx, key, goredis.Z{Score: float64(now.UnixMilli()), Member: tenant})
		// Реестр без отметок дольше срока реестров сборщик вычистил бы
		// целиком: срок ключа убирает его за процессами, которые больше не
		// запустятся.
		p.PExpire(ctx, key, s.registryTTL()+enlistInterval)
		return nil
	})
	if err != nil {
		s.log.Error("арендатор не отмечен в реестре сборщика мусора: его историю до следующей отметки "+
			"уберёт только срок ключей", slog.String("tenant", tenant), slog.Any("error", err))
	}
}

// enlistDue отвечает, пора ли отметить арендатора, и запоминает отметку.
// Часы, ушедшие назад, — повод отметить заново.
func (s *Store) enlistDue(tenant string, now time.Time) bool {
	s.enlistMu.Lock()
	defer s.enlistMu.Unlock()
	if last, ok := s.enlisted[tenant]; ok && !now.Before(last) && now.Sub(last) < enlistInterval {
		return false
	}
	s.enlisted[tenant] = now
	return true
}

// tenants — арендаторы реестра сборщика, страницами ZSCAN по gcBatch.
// Арендатор, пробывший в реестре весь обход, попадёт в ответ хотя бы раз
// (гарантия SCAN), повторы убираются.
func (s *Store) tenants(ctx context.Context) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	var cursor uint64
	for {
		page, next, err := s.tenantsPage(ctx, cursor)
		if err != nil {
			return nil, fmt.Errorf("чтение реестра арендаторов: %w", err)
		}
		for _, tenant := range page {
			if !seen[tenant] {
				seen[tenant] = true
				out = append(out, tenant)
			}
		}
		if next == 0 {
			return out, nil
		}
		cursor = next
	}
}

// tenantsPage — одна страница tenants, своей операцией со сроком
// store.op_timeout. Ответ ZSCAN — член и ранг попеременно.
func (s *Store) tenantsPage(ctx context.Context, cursor uint64) ([]string, uint64, error) {
	ctx, cancel := s.pool.op(ctx)
	defer cancel()
	pairs, next, err := s.client.ZScan(ctx, s.tenantsKey(), cursor, "", gcBatch).Result()
	if err != nil {
		return nil, 0, err
	}
	page := make([]string, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		page = append(page, pairs[i])
	}
	return page, next, nil
}

// forgetStale вычёркивает арендаторов, не отмеченных дольше срока реестров и
// интервала отметки: всё записанное ими протухло (см. шапку файла). Одна
// команда по рангу: отметка, пришедшая в тот же миг, ранг поднимает, и её
// арендатор не вычёркивается.
func (s *Store) forgetStale(ctx context.Context, now time.Time) error {
	ctx, cancel := s.pool.op(ctx)
	defer cancel()
	before := "(" + strconv.FormatInt(now.Add(-(s.registryTTL()+enlistInterval)).UnixMilli(), 10)
	if err := s.client.ZRemRangeByScore(ctx, s.tenantsKey(), "-inf", before).Err(); err != nil {
		return fmt.Errorf("вычёркивание арендаторов из реестра: %w", err)
	}
	return nil
}
