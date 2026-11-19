package packaging

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// indexRowRe — строка индекса docs/adr/README.md: «| NNNN | [Заголовок](файл) | Суть |».
var indexRowRe = regexp.MustCompile(`^\| (\d{4}) \| \[(.*?)\]\(([^)\s]+)\) \| (.*) \|$`)

// amendedRe — признак правки принятой записи в строке статуса: решение
// уточнено, дополнено, заменено (и частично), снято другой записью, или
// поправка. Действительный залог («уточняет», «заменяет») — это то, что запись
// делает с другими, а не то, что сделали с ней.
var amendedRe = regexp.MustCompile(`(?i)уточнен|уточнён|дополнен|заменен|заменён|снят|поправк`)

// statusLinkRe — ссылка на запись в строке статуса; adrRe — номер записи в
// тексте после замены ссылок; clauseRe — граница предложения или части,
// разделённой «;» (точка внутри `Store.Commit` границей не считается).
var (
	statusLinkRe = regexp.MustCompile(`\[(ADR-\d{4})\]\([^)]*\)`)
	adrRe        = regexp.MustCompile(`ADR-\d{4}`)
	clauseRe     = regexp.MustCompile(`; |\. `)
)

// Индекс ADR — навигация по записям, и правка записи без правки индекса
// оставляла его устаревшим: заголовки, сокращённые против записи, и записи,
// уточнённые другими или с поправками, без пометки в строке индекса. Правило
// docs/adr/README.md: у принятой записи меняются строка статуса и раздел
// «Поправки», и индекс показывает это жирной пометкой в начале «Сути». Тест
// держит обе стороны: у каждой записи — ровно одна строка с её заголовком, у
// исправленной — пометка, а пометка без правки — тоже ошибка.
func TestADRIndexMatchesRecords(t *testing.T) {
	dir := filepath.Join("..", "..", "docs", "adr")
	index, err := os.ReadFile(filepath.Join(dir, "README.md"))
	require.NoErrorf(t, err, "индекс docs/adr/README.md обязан читаться")
	type row struct{ number, title, body string }
	rows := map[string][]row{}
	for line := range strings.Lines(string(index)) {
		if m := indexRowRe.FindStringSubmatch(strings.TrimRight(line, "\n")); m != nil {
			rows[m[3]] = append(rows[m[3]], row{m[1], m[2], m[4]})
		}
	}

	records, err := filepath.Glob(filepath.Join(dir, "[0-9][0-9][0-9][0-9]-*.md"))
	require.NoError(t, err)
	require.GreaterOrEqualf(t, len(records), 78, "записей ADR найдено %d — каталог не тот", len(records))
	for _, path := range records {
		file := filepath.Base(path)
		data, err := os.ReadFile(path)
		require.NoErrorf(t, err, "%s обязан читаться", file)
		text := string(data)
		heading, _, _ := strings.Cut(text, "\n")
		title, ok := strings.CutPrefix(heading, "# ADR-"+file[:4]+". ")
		if !assert.Truef(t, ok, "%s: первая строка — «# ADR-%s. Заголовок», а не %q", file, file[:4], heading) {
			continue
		}
		found := rows[file]
		delete(rows, file)
		if !assert.Lenf(t, found, 1, "%s: в индексе обязана быть ровно одна строка, найдено %d", file, len(found)) {
			continue
		}
		r := found[0]
		assert.Equalf(t, file[:4], r.number, "%s: номер строки индекса — номер записи", file)
		assert.Equalf(t, title, r.title, "%s: заголовок в индексе — заголовок записи", file)

		amenders := amendedBy(statusOf(text))
		corrected := strings.Contains(text, "\n## Поправки\n")
		amended := len(amenders) > 0 || amendedRe.MatchString(statusOf(text)) || corrected
		mark, marked := markOf(r.body)
		switch {
		case amended && !marked:
			t.Errorf("%s: запись уточнена, заменена или исправлена поправкой — «Суть» в индексе обязана "+
				"начинаться жирной пометкой об этом", file)
		case marked && !amended:
			t.Errorf("%s: жирная пометка в индексе, а в статусе записи правки нет и раздела «Поправки» нет", file)
		}
		if !marked {
			continue
		}
		for _, adr := range amenders {
			assert.Containsf(t, mark, adr, "%s: статус говорит, что запись правила %s, — пометка в индексе "+
				"обязана её назвать: %q", file, adr, mark)
		}
		if corrected {
			assert.Regexpf(t, `(?i)поправк`, mark, "%s: у записи есть «Поправки» — пометка в индексе "+
				"обязана их назвать: %q", file, mark)
		}
	}
	for file := range rows {
		t.Errorf("строка индекса ссылается на %s, а такой записи нет", file)
	}
}

// amendedBy — записи, которые по строке статуса правили эту: номера ADR,
// названные в части статуса после причастия правки («уточнено ADR-0040»).
// Номера до причастия — то, что делает сама запись («уточняет ADR-0006: …
// снят тем, что»), и в пометку они не входят.
func amendedBy(status string) []string {
	status = statusLinkRe.ReplaceAllString(strings.ReplaceAll(status, "\n", " "), "$1")
	var adrs []string
	for _, clause := range clauseRe.Split(status, -1) {
		at := amendedRe.FindStringIndex(clause)
		if at == nil {
			continue
		}
		adrs = append(adrs, adrRe.FindAllString(clause[at[0]:], -1)...)
	}
	return adrs
}

// markOf — жирная пометка в начале «Сути» строки индекса.
func markOf(body string) (string, bool) {
	rest, ok := strings.CutPrefix(body, "**")
	if !ok {
		return "", false
	}
	mark, _, ok := strings.Cut(rest, "**")
	return mark, ok
}

// statusOf — абзац «**Статус:**» записи: от метки до первой пустой строки.
func statusOf(text string) string {
	_, status, ok := strings.Cut(text, "**Статус:**")
	if !ok {
		return ""
	}
	status, _, _ = strings.Cut(status, "\n\n")
	return status
}
