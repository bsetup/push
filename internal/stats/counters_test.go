package stats

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// Счётчики WebSocket и опросов ведутся порознь: подключение растит значение
// своего транспорта, отключение убавляет, как websockets и pollings у
// оригинала (statistics.js:59-66).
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

// Открытия и закрытия из многих горутин не теряются (NFR-02): транспорт считает
// соединения, а запись процесса читает счётчики из другой горутины.
func TestCountersSurviveConcurrentUse(t *testing.T) {
	c := NewCounters()

	// Каждая горутина открывает по два соединения и закрывает одно: потерянный
	// инкремент или декремент сдвинул бы итог, а равный счёт открытий и
	// закрытий его бы спрятал.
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
