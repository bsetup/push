package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fragmentMark — первая строка блока ```toml, который показывает часть
// конфигурации, а не файл целиком. Такой блок дописывается к
// минимальной конфигурации и проверяется вместе с ней.
const fragmentMark = "# фрагмент"

// docBlock — блок ```toml документации и место, где он стоит.
type docBlock struct {
	where string
	body  string
}

// tomlBlocks — все блоки ```toml документов, которые читает человек:
// корневые *.md (README.md и другие), docs/*.md и записи ADR.
func tomlBlocks(t *testing.T) []docBlock {
	t.Helper()
	root := filepath.Join("..", "..")
	var files []string
	for _, pattern := range []string{"*.md", "docs/*.md", "docs/adr/*.md"} {
		found, err := filepath.Glob(filepath.Join(root, pattern))
		require.NoErrorf(t, err, "шаблон %s", pattern)
		files = append(files, found...)
	}

	var blocks []docBlock
	for _, file := range files {
		src, err := os.ReadFile(file)
		require.NoErrorf(t, err, "документ %s", file)
		var body []string
		var start int
		inside, isTOML := false, false
		for n, line := range strings.Split(string(src), "\n") {
			switch {
			case !inside && strings.HasPrefix(line, "```"):
				inside, isTOML, start, body = true, strings.TrimPrefix(line, "```") == "toml", n+1, nil
			case inside && line == "```":
				if isTOML {
					rel, _ := filepath.Rel(root, file)
					blocks = append(blocks, docBlock{fmt.Sprintf("%s:%d", rel, start), strings.Join(body, "\n") + "\n"})
				}
				inside = false
			case inside:
				body = append(body, line)
			}
		}
	}
	return blocks
}

// Каждый блок ```toml документации — обещание читателю, что его можно взять в
// работу как есть: пример §2.2 deployment.md с несуществующими ключами
// rate_limit_rps и rate_limit_burst отвергался config и вёл к нерабочей
// установке, а цитаты пресетов с ключом-плейсхолдером — к серверу с
// общеизвестным ключом. Поэтому каждый блок проходит саму
// подкоманду config: полный — как есть, фрагмент (первая строка «# фрагмент»)
// — дописанным к минимальной конфигурации. Значения ключей в блоках нет вовсе:
// ключи арендаторов приходят переменными, как и задумано у шаблонов без
// ключа (ADR-0006); пары TLS — самоподписанные, config их загружает (FR-51).
func TestEveryTOMLBlockOfDocumentationPassesConfig(t *testing.T) {
	blocks := tomlBlocks(t)
	require.GreaterOrEqualf(t, len(blocks), 6, "блоков ```toml найдено %d — разбор документов сломался", len(blocks))

	for _, block := range blocks {
		t.Run(block.where, func(t *testing.T) {
			src := block.body
			if strings.HasPrefix(src, fragmentMark) {
				src = completeFragment(t, src)
			}
			var doc struct {
				Listener []struct {
					TLS map[string]any `toml:"tls"`
				} `toml:"listener"`
				Tenant []struct {
					ID  string `toml:"id"`
					Key string `toml:"key"`
				} `toml:"tenant"`
			}
			_, err := toml.Decode(src, &doc)
			require.NoErrorf(t, err, "блок %s обязан быть TOML:\n%s", block.where, src)

			// Ключ подписи в документе не пишется вовсе: значение, переписанное
			// из примера, — общеизвестный ключ. Блок берёт его из
			// окружения, как пресеты (ADR-0006).
			for _, tn := range doc.Tenant {
				assert.Emptyf(
					t,
					tn.Key,
					"блок %s показывает значение ключа арендатора %q — ключ задаётся переменной",
					block.where,
					tn.ID,
				)
				// Имя переменной — id в верхнем регистре, «.» и «-» — «_»
				// (ADR-0066); тест строит его сам, как оператор по документу.
				name := strings.ToUpper(strings.NewReplacer(".", "_", "-", "_").Replace(tn.ID))
				t.Setenv("BSPUSH_TENANT_"+name+"_KEY", "ключ-арендатора-"+tn.ID)
			}
			for i, l := range doc.Listener {
				if l.TLS != nil {
					cert, key := tlsFiles(t)
					t.Setenv(fmt.Sprintf("BSPUSH_LISTENER_%d_TLS_CERT_FILE", i), cert)
					t.Setenv(fmt.Sprintf("BSPUSH_LISTENER_%d_TLS_KEY_FILE", i), key)
				}
			}
			var out, errOut bytes.Buffer

			code := run([]string{"config", "-config", writeConfig(t, src)}, &out, &errOut)

			assert.Zerof(t, code, "блок %s не проходит config:\n%s\nstderr: %s", block.where, src, errOut.String())
		})
	}
}

// completeFragment дописывает фрагмент до конфигурации, которую config
// проверяет целиком: недостаёт ему обычно пути к базе — пресет standalone без
// него не стартует — и арендатора: без [[tenant]] при источнике арендаторов
// config нет ни одного ключа подписи (ADR-0067). Ключ арендатора, как и у
// арендаторов самого блока, приходит переменной.
func completeFragment(t *testing.T, src string) string {
	t.Helper()
	var tables struct {
		Store   map[string]any          `toml:"store"`
		Tenants struct{ Source string } `toml:"tenants"`
		Tenant  []map[string]any        `toml:"tenant"`
	}
	_, err := toml.Decode(src, &tables)
	require.NoErrorf(t, err, "фрагмент обязан быть TOML:\n%s", src)
	if tables.Store == nil {
		src += fmt.Sprintf("\n[store]\ndsn = %q\n", filepath.Join(t.TempDir(), "store.db"))
	}
	if len(tables.Tenant) == 0 && (tables.Tenants.Source == "" || tables.Tenants.Source == "config") {
		src += "\n[[tenant]]\nid = \"default\"\n"
	}
	return src
}
