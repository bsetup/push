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

func TestOwnRecordPublicationRefreshesPeers(t *testing.T) {
	presence := memory.NewPresence(memory.PresenceOptions{})
	process := stats.NewProcess(stats.ProcessOptions{UID: peersUID, Presence: presence})
	// missing увеличивается до refreshes, чтобы результат был виден читателю.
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

type failingPresence struct{ attempts atomic.Int32 }

func (p *failingPresence) PublishStats(context.Context, push.ProcessStats) error {
	p.attempts.Add(1)
	return errors.New("реестр недоступен")
}

func (p *failingPresence) Processes(context.Context) ([]push.ProcessStats, error) { return nil, nil }

func (p *failingPresence) RemoveStats(context.Context, string) error { return nil }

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
