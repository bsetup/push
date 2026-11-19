package version

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Сборка без -ldflags (go run, go test, go build без Makefile) оставляет Version
// пустой, и String отдаёт dev.
func TestStringFallsBackToDevWhenVersionUnset(t *testing.T) {
	prev := Version
	t.Cleanup(func() { Version = prev })

	Version = ""

	assert.Equalf(t, "dev", String(), "сборка без -ldflags должна давать версию dev, а не пустую строку")
}

func TestStringReturnsValueFromLdflags(t *testing.T) {
	prev := Version
	t.Cleanup(func() { Version = prev })

	Version = "v1.2.3-4-gabcdef"

	assert.Equalf(t, "v1.2.3-4-gabcdef", String(), "версия из -ldflags должна отдаваться дословно")
}
