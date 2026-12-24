// Command trace сверяет трассируемость требований: у каждого FR и NFR из
// docs/requirements/ ровно одна строка в таблице раздела «Требования и
// проверки» документа docs/requirements/traceability.md, у каждой строки — тест или
// названная проверка, а каждый названный тест существует в названном пакете.
// Тест в таблице пишется с пакетом, `internal/app.TestX`: так одноимённый тест
// другого пакета не выдаёт себя за удалённый. Существование спрашивается у
// самого go test -list по всем пакетам и со всеми тегами тестов (backends,
// load): иначе переименованный или удалённый тест остался бы в таблице
// свидетельством проверки, которой нет. Расхождение — отказ make audit.
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strings"
)

const (
	modulePath      = "bsetup-push"
	requirementsDir = "docs/requirements/"
	tracePath       = requirementsDir + "traceability.md"

	// sectionTitle — раздел документа с таблицей. Раздел кончается следующим
	// заголовком второго уровня или концом файла: строки других таблиц
	// документа не читаются.
	sectionTitle = "## Требования и проверки"

	// testTags — теги, за которыми живут тесты: backends — драйверы на живых
	// сервисах, load — нагрузочные сценарии. Харнессы под тегом harness —
	// программы, а не тесты.
	testTags = "backends,load"
)

func main() {
	// Ctrl-C обрывает и дочерний go test: контекст привязан к команде.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	listed, err := listTests(ctx)
	stop()
	if err != nil {
		fmt.Fprintf(os.Stderr, "trace: %v\n", err)
		os.Exit(2)
	}
	problems, err := check(os.DirFS("."), listed)
	if err != nil {
		fmt.Fprintf(os.Stderr, "trace: %v\n", err)
		os.Exit(2)
	}
	if len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "trace: трассируемость требований расходится с %s:\n", tracePath)
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "  - %s\n", p)
		}
		os.Exit(1)
	}
}

var (
	requirementRe = regexp.MustCompile(`^- \*\*((?:FR|NFR)-\d+)\*\*(?:[ \t\r]|$)`)
	rowRe         = regexp.MustCompile(`^\|\s*((?:FR|NFR)-\d+)\s*\|([^|]*)\|([^|]*)\|\s*$`)
	codeRe        = regexp.MustCompile("`([^`]+)`")
	testNameRe    = regexp.MustCompile(`^(?:Test|Fuzz|Example|Benchmark)[A-Za-z0-9_]*$`)
	qualifiedRe   = regexp.MustCompile(`^([a-z0-9_][a-z0-9_./-]*)\.((?:Test|Fuzz|Example|Benchmark)[A-Za-z0-9_]*)$`)
)

// row — строка таблицы: требование, названные тесты и проверка иначе чем
// тестом (make-цель, харнесс, ревью).
type row struct {
	id        string
	tests     []test
	bare      []string
	otherwise string
}

// test — тест таблицы: пакет относительно модуля и имя.
type test struct{ pkg, name string }

func (t test) String() string { return t.pkg + "." + t.name }

// check возвращает расхождения требований, таблицы и тестов в порядке строк.
// listed — тесты по пакетам, пакет — путь относительно модуля.
func check(fsys fs.FS, listed map[string]map[string]bool) ([]string, error) {
	reqs, err := readRequirements(fsys)
	if err != nil {
		return nil, err
	}
	rows, err := readTable(fsys)
	if err != nil {
		return nil, err
	}

	var problems []string
	seen := map[string]bool{}
	for _, r := range rows {
		switch {
		case seen[r.id]:
			problems = append(problems, r.id+": строка повторяется")
		case !slices.Contains(reqs, r.id):
			problems = append(problems, fmt.Sprintf("%s: такого требования нет в %s", r.id, requirementsDir))
		}
		seen[r.id] = true
		if len(r.tests) == 0 && len(r.bare) == 0 && r.otherwise == "" {
			problems = append(problems, r.id+": не названо ни теста, ни иной проверки")
		}
		for _, name := range r.bare {
			problems = append(problems, fmt.Sprintf("%s: тест %s назван без пакета — «путь.%s»", r.id, name, name))
		}
		for _, tt := range r.tests {
			if !listed[tt.pkg][tt.name] {
				problems = append(problems, fmt.Sprintf("%s: теста %s нет в go test -list пакета %s", r.id, tt.name, tt.pkg))
			}
		}
	}
	for _, id := range reqs {
		if !seen[id] {
			problems = append(problems, id+": требования нет в таблице")
		}
	}
	return problems, nil
}

// readRequirements читает определения вне блоков кода в порядке глав и строк.
func readRequirements(fsys fs.FS) ([]string, error) {
	sources := []struct{ file, prefix string }{
		{file: "functional.md", prefix: "FR-"},
		{file: "nonfunctional.md", prefix: "NFR-"},
	}
	var ids []string
	seen := map[string]bool{}
	for _, source := range sources {
		path := requirementsDir + source.file
		data, err := fs.ReadFile(fsys, path)
		if err != nil {
			return nil, fmt.Errorf("требования: %w", err)
		}
		start := len(ids)
		var fence string
		for line := range strings.SplitSeq(string(data), "\n") {
			// Четыре пробела или табуляция — код с отступом, не ограда
			// верхнего уровня. Определения с таким отступом тоже не читаются.
			trimmed := strings.TrimLeft(line, " ")
			if len(line)-len(trimmed) > 3 || strings.HasPrefix(trimmed, "\t") {
				continue
			}
			switch {
			case fence != "":
				closing := strings.TrimRight(trimmed, " \t\r")
				if strings.HasPrefix(closing, fence) && strings.TrimLeft(closing, fence[:1]) == "" {
					fence = ""
				}
				continue
			case strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~"):
				n := len(trimmed) - len(strings.TrimLeft(trimmed, trimmed[:1]))
				fence = trimmed[:n]
				continue
			}
			m := requirementRe.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			id := m[1]
			if !strings.HasPrefix(id, source.prefix) {
				return nil, fmt.Errorf("%s: требование %s вместо %sNN", path, id, source.prefix)
			}
			if seen[id] {
				return nil, fmt.Errorf("%s: повторное определение %s", path, id)
			}
			seen[id] = true
			ids = append(ids, id)
		}
		if len(ids) == start {
			return nil, fmt.Errorf("%s: нет определений %sNN", path, source.prefix)
		}
	}
	return ids, nil
}

// readTable читает таблицу трассируемости.
func readTable(fsys fs.FS) ([]row, error) {
	data, err := fs.ReadFile(fsys, tracePath)
	if err != nil {
		return nil, fmt.Errorf("трассируемость: %w", err)
	}
	var (
		rows            []row
		inside, present bool
	)
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.TrimSpace(line) == sectionTitle:
			inside, present = true, true
			continue
		case inside && strings.HasPrefix(line, "## "):
			inside = false
		}
		if !inside {
			continue
		}
		m := rowRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		r := row{id: m[1]}
		for _, c := range codeRe.FindAllStringSubmatch(m[2], -1) {
			switch q := qualifiedRe.FindStringSubmatch(c[1]); {
			case q != nil:
				r.tests = append(r.tests, test{pkg: q[1], name: q[2]})
			case testNameRe.MatchString(c[1]):
				r.bare = append(r.bare, c[1])
			}
		}
		if other := strings.TrimSpace(m[3]); other != "—" && other != "-" {
			r.otherwise = other
		}
		rows = append(rows, r)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("трассируемость: %w", err)
	}
	if !present {
		return nil, errors.New("в " + tracePath + " нет раздела «" + strings.TrimPrefix(sectionTitle, "## ") + "»")
	}
	return rows, nil
}

// listTests — тесты верхнего уровня всех пакетов модуля со всеми тегами
// тестов, как их перечисляет go test -list, по пакетам.
func listTests(ctx context.Context) (map[string]map[string]bool, error) {
	cmd := exec.CommandContext(ctx, "go", "test", "-tags", testTags, "-list", "^(Test|Fuzz|Example|Benchmark)", "./...")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go test -list: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return parseList(out), nil
}

// parseList раскладывает вывод go test -list по пакетам: имена тестов пакета
// идут перед его строкой итога «ok …», «? … [no test files]» или «FAIL …»,
// пакеты выводятся по одному целиком.
func parseList(out []byte) map[string]map[string]bool {
	listed := map[string]map[string]bool{}
	var names []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if testNameRe.MatchString(line) {
			names = append(names, line)
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || (fields[0] != "ok" && fields[0] != "?" && fields[0] != "FAIL") {
			continue
		}
		pkg := strings.TrimPrefix(strings.TrimPrefix(fields[1], modulePath), "/")
		if listed[pkg] == nil {
			listed[pkg] = map[string]bool{}
		}
		for _, n := range names {
			listed[pkg][n] = true
		}
		names = nil
	}
	return listed
}
