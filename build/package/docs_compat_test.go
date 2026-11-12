package packaging

import (
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var adrLinkRe = regexp.MustCompile(`\]\(adr/((\d{4})-[a-z0-9-]+\.md)\)`)

// NFR-05: всякое сознательное отклонение от оригинала зафиксировано ADR с
// отвергнутой альтернативой, а сводка отклонений — §12 compatibility.md. Аудит
// перед 1.0.0 (П9-10) нашёл в ней строки, ссылавшиеся на требования и разделы
// вместо ADR, номера 21 и 22 дважды, а ADR-0020 и ADR-0021 — вне сводки. Тест
// держит обе стороны: номера сплошные, у каждой строки — существующая запись,
// и каждая запись каталога docs/adr/ — либо в таблице, либо в списке записей,
// которые контракта не меняют.
func TestEveryDeviationOfCompatibilityHasADR(t *testing.T) {
	doc := readDoc(t, "compatibility.md")
	from := strings.Index(doc, "## 12. Сводка отклонений от оригинала")
	require.Positivef(t, from, "в compatibility.md нет раздела «## 12. Сводка отклонений от оригинала»")
	section := doc[from:]
	if next := strings.Index(section[1:], "\n## "); next > 0 {
		section = section[:next+1]
	}

	inTable := map[string]bool{}
	var rows int
	var rest []string
	for _, line := range strings.Split(section, "\n") {
		cells := strings.Split(line, "|")
		if !strings.HasPrefix(line, "| ") || len(cells) < 5 {
			rest = append(rest, line)
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(cells[1]))
		if err != nil {
			continue // заголовок таблицы
		}
		rows++
		assert.Equalf(t, rows, n, "строка %d сводки несёт номер %d — номера сплошные и без повторов", rows, n)

		links := adrLinkRe.FindAllStringSubmatch(cells[3], -1)
		assert.NotEmptyf(t, links, "у отклонения №%d нет ссылки на ADR в столбце «ADR»: %q", n, strings.TrimSpace(cells[3]))
		for _, l := range links {
			assert.FileExistsf(
				t,
				filepath.Join("..", "..", "docs", "adr", l[1]),
				"отклонение №%d ссылается на несуществующую запись",
				n,
			)
			inTable[l[2]] = true
		}
	}
	require.GreaterOrEqualf(t, rows, 30, "строк сводки найдено %d — разбор таблицы сломался", rows)

	outside := map[string]bool{}
	for _, l := range adrLinkRe.FindAllStringSubmatch(strings.Join(rest, "\n"), -1) {
		outside[l[2]] = true
	}

	records, err := filepath.Glob(filepath.Join("..", "..", "docs", "adr", "[0-9][0-9][0-9][0-9]-*.md"))
	require.NoError(t, err)
	require.NotEmptyf(t, records, "каталог docs/adr/ обязан существовать")
	for _, path := range records {
		number := filepath.Base(path)[:4]
		switch {
		case inTable[number] && outside[number]:
			t.Errorf("ADR-%s и в сводке отклонений, и в списке записей без отклонения — одно из двух", number)
		case !inTable[number] && !outside[number]:
			t.Errorf("ADR-%s нет ни в сводке отклонений §12, ни в списке записей, которые контракта не меняют", number)
		}
	}
	for number := range inTable {
		assert.Truef(t, slices.ContainsFunc(records, func(p string) bool { return filepath.Base(p)[:4] == number }),
			"сводка ссылается на ADR-%s, которого нет в docs/adr/", number)
	}
}
