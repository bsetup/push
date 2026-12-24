//go:build backends && race

package sqldb

// Под -race sync.Pool меняет число выделений.
const raceDetector = true
