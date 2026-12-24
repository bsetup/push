package stats

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConnectionGaugesCountEachTransportApart(t *testing.T) {
	c := NewCounters()

	c.WebSocketOpened()
	c.WebSocketOpened()
	c.PollingOpened()
	c.PollingOpened()
	c.PollingOpened()
	c.WebSocketClosed()
	c.PollingClosed()

	ws, poll := c.Connections()
	require.Equalf(t, 1, ws, "из двух WebSocket-соединений одно закрыто")
	require.Equalf(t, 2, poll, "из трёх опросов один закрыт")
}

func TestCountersSurviveConcurrentUse(t *testing.T) {
	c := NewCounters()

	// Равное число открытий и закрытий скрыло бы потерянные операции.
	const workers, rounds = 8, 100
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range rounds {
				c.WebSocketOpened()
				c.WebSocketOpened()
				c.PollingOpened()
				c.PollingOpened()
				c.WebSocketClosed()
				c.PollingClosed()
				c.Connections()
			}
		})
	}
	wg.Wait()

	ws, poll := c.Connections()
	require.Equalf(t, workers*rounds, ws, "ни одного открытия и закрытия WebSocket не должно потеряться")
	require.Equalf(t, workers*rounds, poll, "ни одного открытия и закрытия опроса не должно потеряться")
}
