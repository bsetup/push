// Command docwidth проверяет ширину строк Markdown, которые изменение добавило
// или переписало. Документы проекта переносятся вручную около 100 знаков в
// строке (предел limit; CLAUDE.md, «Документы и ADR»), и без проверки новый
// абзац ложится рваными или слишком длинными строками незаметно для автора.
//
// Смотрятся только новые строки: от точки ответвления от main (git
// merge-base) до рабочего дерева, с незакоммиченными правками и новыми
// файлами. Старые длинные строки правкой не задеты и отказа не дают. Строка
// таблицы, строка блока кода, заголовок и строка без пробела после отступа и
// маркера списка (длинная ссылка, путь) не переносятся и не проверяются.
package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// limit — ширина строки документа в знаках, не в байтах: кириллица в UTF-8 —
// два байта на знак.
const limit = 100

func main() {
	ctx := context.Background()
	if _, err := git(ctx, "rev-parse", "--is-inside-work-tree"); err != nil {
		if !strings.Contains(err.Error(), "not a git repository") {
			fmt.Fprintf(os.Stderr, "docwidth: %v\n", err)
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, "docwidth: не git-дерево — новых строк не определить, проверка пропущена")
		return
	}
	base, note := baseCommit(ctx)
	if note != "" {
		fmt.Fprintf(os.Stderr, "docwidth: %s\n", note)
	}
	added, err := addedLines(ctx, base)
	if err != nil {
		fmt.Fprintf(os.Stderr, "docwidth: %v\n", err)
		os.Exit(2)
	}

	problems, err := check(os.DirFS("."), added, limit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "docwidth: %v\n", err)
		os.Exit(2)
	}
	if len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "docwidth: новые строки документов длиннее %d знаков — перенести по соседним абзацам:\n",
			limit)
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "  - %s\n", p)
		}
		os.Exit(1)
	}
}

// baseCommit — коммит, от которого строки считаются новыми: DOCWIDTH_BASE,
// иначе main, иначе origin/main — через merge-base с HEAD. На самой main это
// HEAD, и проверяются только незакоммиченные строки. Без обеих веток или без
// точки ответвления (CI с неглубоким клоном) — тоже HEAD, с записью note:
// проверка не молчит о том, что сузилась.
func baseCommit(ctx context.Context) (base, note string) {
	ref := os.Getenv("DOCWIDTH_BASE")
	if ref == "" {
		for _, candidate := range []string{"main", "origin/main"} {
			if _, missing := git(ctx, "rev-parse", "--verify", "--quiet", candidate+"^{commit}"); missing == nil {
				ref = candidate
				break
			}
		}
	}
	if ref == "" {
		return "HEAD", "нет ни main, ни origin/main — проверяются только незакоммиченные строки"
	}
	out, err := git(ctx, "merge-base", ref, "HEAD")
	if err != nil {
		return "HEAD", "точки ответвления от " + ref + " нет (неглубокий клон?) — проверяются только " +
			"незакоммиченные строки"
	}
	return strings.TrimSpace(out), ""
}

// git исполняет git с аргументами и возвращает вывод; отказ несёт stderr —
// на английском (LC_ALL=C), чтобы «not a git repository» узнавалось при любой
// локали.
func git(ctx context.Context, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	// Аргументы — константы программы и DOCWIDTH_BASE разработчика.
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // G204: см. выше
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
