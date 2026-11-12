package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/push"
	"bsetup-push/internal/stats"
)

const peersUID = "host-a-1-peers"

// runStatsLoop крутит цикл публикации записи процесса с коротким периодом до
// конца теста.
func runStatsLoop(t *testing.T, process *stats.Process, refresh func(context.Context)) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		publishStats(ctx, process, 5*time.Millisecond, discardLogger(), refresh)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// После каждой удачной публикации своей записи процесс перечитывает реестр
// процессов: ядро помнит, есть ли в кластере другие инстансы, и по этому знанию
// решает, снимать ли соединения после разрыва шины (ADR-0044). Чтение идёт
// после публикации, а не само по себе: своя запись в реестре в этот момент
// заведомо есть, и реестр без неё ядро вправе считать стёртым.
func TestOwnRecordPublicationRefreshesPeers(t *testing.T) {
	presence := memory.NewPresence(memory.PresenceOptions{})
	process := stats.NewProcess(stats.ProcessOptions{UID: peersUID, Presence: presence})
	// missing считается раньше refreshes: читая оба, пока цикл крутится, тест
	// видит перечитывание учтённым только вместе с его исходом.
	var refreshes, missing atomic.Int32
	runStatsLoop(t, process, func(ctx context.Context) {
		procs, err := presence.Processes(ctx)
		if err != nil || len(procs) != 1 || procs[0].UID != peersUID {
			missing.Add(1)
		}
		refreshes.Add(1)
	})

	require.Eventuallyf(t, func() bool { return refreshes.Load() >= 3 }, 2*time.Second, time.Millisecond,
		"после каждой публикации своей записи реестр обязан перечитываться, перечитан %d раз", refreshes.Load())
	assert.Zerof(t, missing.Load(), "к каждому перечитыванию своя запись в реестре обязана уже лежать, а не лежала %d раз",
		missing.Load())
}

// failingPresence — реестр, в который запись процесса не публикуется.
type failingPresence struct{ attempts atomic.Int32 }

func (p *failingPresence) PublishStats(context.Context, push.ProcessStats) error {
	p.attempts.Add(1)
	return errors.New("реестр недоступен")
}

func (p *failingPresence) Processes(context.Context) ([]push.ProcessStats, error) { return nil, nil }

func (p *failingPresence) RemoveStats(context.Context, string) error { return nil }

// Неудачная публикация реестр не перечитывает: своей записи в нём нет, и
// прочитанное ничего не сказало бы о других инстансах.
func TestFailedOwnRecordPublicationDoesNotRefreshPeers(t *testing.T) {
	presence := &failingPresence{}
	process := stats.NewProcess(stats.ProcessOptions{UID: peersUID, Presence: presence})
	var refreshes atomic.Int32
	runStatsLoop(t, process, func(context.Context) { refreshes.Add(1) })

	require.Eventuallyf(t, func() bool { return presence.attempts.Load() >= 3 }, 2*time.Second, time.Millisecond,
		"цикл обязан пытаться публиковать запись и при недоступном реестре")
	assert.Zerof(
		t,
		refreshes.Load(),
		"после неудачной публикации реестр не перечитывается, перечитан %d раз",
		refreshes.Load(),
	)
}
