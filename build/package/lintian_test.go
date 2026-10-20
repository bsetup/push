package packaging

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const lintianOverrides = "/usr/share/lintian/overrides/bsetup-pushd"

// Замечания lintian, с которыми пакет живёт сознательно (П10-08, П10-16).
// Подавление без причины прячет и следующее, настоящее замечание того же
// тега, поэтому у каждой строки обязан быть комментарий-обоснование, а
// список тегов — закрытым: новый тег — новое решение, а не дописанная строка.
var acceptedLintianTags = map[string]string{
	"statically-linked-binary":          "бинарь статический по построению (NFR-27)",
	"maintainer-script-calls-systemctl": "deb-systemd-invoke потянул бы зависимость сверх passwd (NFR-28)",
	"no-manual-page":                    "справка — bsetup-pushd -h и docs/",
	"non-standard-file-perm":            "конфигурации несут ключ подписи (NFR-22)",
}

func TestLintianOverridesAreJustifiedAndClosed(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	lines := strings.Split(strings.TrimRight(string(readTree(t, dest, lintianOverrides)), "\n"), "\n")

	seen := map[string]bool{}
	for i, line := range lines {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		pkg, rest, ok := strings.Cut(line, ": ")
		require.Truef(t, ok, "строка подавления %q не в формате «пакет: тег [указатель]»", line)
		assert.Equalf(t, "bsetup-pushd", pkg, "подавление обязано называть свой пакет: %q", line)

		tag := strings.Fields(rest)[0]
		_, accepted := acceptedLintianTags[tag]
		assert.Truef(t, accepted, "тег %q не входит в принятые сознательно — это новое решение: %q", tag, line)
		// Над подавлением — комментарий с причиной; соседние подавления одного
		// решения делят один комментарий.
		above := i - 1
		for above >= 0 && strings.HasPrefix(lines[above], "bsetup-pushd: ") {
			above--
		}
		assert.Truef(t, above >= 0 && strings.HasPrefix(lines[above], "#"),
			"подавление %q обязано идти под комментарием с причиной", line)
		assert.Containsf(t, rest, "[", "подавление %q обязано указывать файл: тег без указателя спрячет его на любом файле", line)
		seen[tag] = true
	}
	for tag := range acceptedLintianTags {
		assert.Truef(t, seen[tag], "принятый тег %s не подавлен — либо замечание исчезло, и его пора убрать из списка", tag)
	}
	assert.Equalf(t, fs.FileMode(0o644), modeOf(t, dest, lintianOverrides), "файл подавлений — обычный файл данных")
}
