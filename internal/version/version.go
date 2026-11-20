// Package version хранит версию сборки, подставляемую линковщиком.
package version

// Version задаётся при сборке через
// -ldflags="-X bsetup-push/internal/version.Version=$(VERSION)" (см. Makefile).
// При сборке без ldflags остаётся пустой.
var Version string

// String возвращает версию сборки. Пустая версия (сборка без ldflags, как у
// go run и go test) подменяется на "dev": журнал и запись процесса, которую
// печатает inspect -processes, не остаются без версии.
func String() string {
	if Version == "" {
		return "dev"
	}
	return Version
}
