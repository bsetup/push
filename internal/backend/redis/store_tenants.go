package redis

import (
	"slices"
	"time"
)

// Арендаторы сборщика хранятся в памяти процесса: запись в карту не требует
// обращения к чужому слоту Redis (ADR-0082).

func (s *Store) note(tenant string) {
	now := s.now()
	s.writtenMu.Lock()
	defer s.writtenMu.Unlock()
	if last, ok := s.written[tenant]; !ok || now.After(last) {
		s.written[tenant] = now
	}
}

func (s *Store) writtenTenants() []string {
	s.writtenMu.Lock()
	defer s.writtenMu.Unlock()
	out := make([]string, 0, len(s.written))
	for tenant := range s.written {
		out = append(out, tenant)
	}
	slices.Sort(out)
	return out
}

func (s *Store) forget(now time.Time) {
	horizon := s.registryTTL()
	s.writtenMu.Lock()
	defer s.writtenMu.Unlock()
	for tenant, last := range s.written {
		if now.Sub(last) > horizon {
			delete(s.written, tenant)
		}
	}
}
