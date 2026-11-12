package stats

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// websockets и pollings — живые значения: они растут на подключении и
// убывают на отключении (statistics.js:59-66).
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

// Счётчики ведут все горутины процесса разом: транспорт считает соединения, а
// запись процесса собирает другая горутина (NFR-02).
func TestCountersSurviveConcurrentUse(t *testing.T) {
	c := NewCounters()

	const workers = 8
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range 100 {
				c.WebSocketOpened()
				c.PollingOpened()
				c.Connections()
			}
		})
	}
	wg.Wait()

	ws, poll := c.Connections()
	require.Equalf(t, workers*100, ws, "ни одного открытия WebSocket не должно потеряться")
	require.Equalf(t, workers*100, poll, "ни одного открытия опроса не должно потеряться")
}
