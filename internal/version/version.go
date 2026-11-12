// Package version хранит версию сборки, подставляемую линковщиком.
package version

// Version задаётся при сборке через
// -ldflags="-X bsetup-push/internal/version.Version=$(VERSION)" (см. Makefile).
// При сборке без ldflags остаётся пустой.
var Version string

// String возвращает версию сборки. Пустое значение означает сборку без
// ldflags — обычный сценарий для go run и go test, — и подменяется на "dev",
// чтобы версия оставалась читаемой в логах и в записи процесса, которую
// печатает inspect -processes.
func String() string {
	if Version == "" {
		return "dev"
	}
	return Version
}
