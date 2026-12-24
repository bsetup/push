package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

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

// LC_ALL=C нужен для распознавания «not a git repository» при любой локали.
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
