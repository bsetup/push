package protocol

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Go↔Go может пройти при нарушении формата клиентов, поэтому проверяем исходники.
func TestPackageSourcesKeepWireInvariants(t *testing.T) {
	sources := packageCode(t)
	require.NotEmptyf(t, sources, "исходники пакета должны находиться рядом с тестом")

	for name, src := range sources {
		assert.NotContainsf(t, src, "protodelim", "%s: кадр не несёт varint-префикса длины, protodelim здесь запрещён", name)

		assert.NotContainsf(t, src, "json.Marshal", "%s: тело легаси-формата не сериализуется, а копируется (ADR-0017)", name)
		assert.NotContainsf(
			t,
			src,
			"json.NewEncoder",
			"%s: тело легаси-формата не сериализуется, а копируется (ADR-0017)",
			name,
		)
		assert.NotContainsf(t, src, "strconv.Quote", "%s: тело легаси-формата не экранируется (ADR-0017)", name)
	}

	assert.Containsf(t, sources["legacy.go"], "json.Valid(",
		"проверка тела на валидность JSON обязана существовать: без неё некому написать предупреждение (FR-23); "+
			"зовёт её публикация, один раз на сообщение")
}

func TestCodeTextsAreLiterals(t *testing.T) {
	src := packageCode(t)["codes.go"]
	require.NotEmptyf(t, src, "codes.go обязан существовать")

	assert.NotContainsf(t, src, `+ "."`, "точка не дописывается к тексту кода программно (FR-25)")
	assert.NotContainsf(t, src, "strings.Title", "тексты кодов не приводятся к регистру")
	assert.Containsf(t, src, `"Too many connections"`,
		"текст 4029 обязан храниться литералом без точки — именно так его видит клиент")
}

// packageCode исключает комментарии, чтобы упоминание запрета не роняло тест.
func packageCode(t *testing.T) map[string]string {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	require.NoError(t, err)

	sources := map[string]string{}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		src, err := os.ReadFile(p)
		require.NoError(t, err)
		sources[p] = stripLineComments(string(src))
	}
	return sources
}

func stripLineComments(src string) string {
	lines := strings.Split(src, "\n")
	for i, line := range lines {
		if idx := strings.Index(line, "//"); idx >= 0 {
			lines[i] = line[:idx]
		}
	}
	return strings.Join(lines, "\n")
}
