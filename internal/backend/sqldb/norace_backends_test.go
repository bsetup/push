//go:build backends && !race

package sqldb

// raceDetector — тесты собраны без -race (race_backends_test.go).
const raceDetector = false
