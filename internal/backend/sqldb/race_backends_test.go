//go:build backends && race

package sqldb

// raceDetector — тесты собраны с -race: счёт выделений у пулов sync.Pool
// под ним другой (TestSinceCopiesEachBodyAtMostTwice).
const raceDetector = true
