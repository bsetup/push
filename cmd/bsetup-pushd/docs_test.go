package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fragmentMark = "# фрагмент"

const confDMark = "# conf.d/"

const tenantsDMark = "# tenants.d/"

type docBlock struct {
	where string
	body  string
}

func readTOMLBlocks(root string) ([]docBlock, error) {
	entries, dirErr := os.ReadDir(root)
	if dirErr != nil {
		return nil, dirErr
	}

	var blocks []docBlock
	read := func(file string) error {
		src, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("документ %s: %w", file, err)
		}
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		var body []string
		var start int
		inside, isTOML := false, false
		for n, line := range strings.Split(string(src), "\n") {
			switch {
			case !inside && strings.HasPrefix(line, "```"):
				inside, isTOML, start, body = true, strings.TrimPrefix(line, "```") == "toml", n+1, nil
			case inside && line == "```":
				if isTOML {
					blocks = append(blocks, docBlock{
						where: fmt.Sprintf("%s:%d", filepath.ToSlash(rel), start),
						body:  strings.Join(body, "\n") + "\n",
					})
				}
				inside = false
			case inside:
				body = append(body, line)
			}
		}
		return nil
	}
	for _, entry := range entries {
		if !entry.IsDir() && filepath.Ext(entry.Name()) == ".md" {
			if err := read(filepath.Join(root, entry.Name())); err != nil {
				return nil, err
			}
		}
	}
	for _, dir := range []string{"docs", "site/content/docs"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(file string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() && filepath.Ext(file) == ".md" {
				return read(file)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return blocks, nil
}

func TestReadTOMLBlocksFindsNestedDocumentation(t *testing.T) {
	root := t.TempDir()
	for file, body := range map[string]string{
		"README.md":                         "```toml\nroot = true\n```\n",
		"docs/topic/deep/reference.md":      "# Заголовок\n\n```toml\nnested = true\n```\n",
		"docs/adr/0001-example.md":          "```toml\nadr = true\n```\n",
		"internal/not-public.md":            "```toml\nignored = true\n```\n",
		"docs/topic/data.txt":               "```toml\nignored = true\n```\n",
		"site/content/docs/topic/public.md": "```toml\npublic = true\n```\n",
	} {
		name := filepath.Join(root, file)
		require.NoErrorf(t, os.MkdirAll(filepath.Dir(name), 0o700), "создание каталога для %s", file)
		require.NoErrorf(t, os.WriteFile(name, []byte(body), 0o600), "создание %s", file)
	}

	blocks, err := readTOMLBlocks(root)

	require.NoErrorf(t, err, "чтение тестовой документации")
	assert.ElementsMatchf(t, []docBlock{
		{where: "README.md:1", body: "root = true\n"},
		{where: "docs/adr/0001-example.md:1", body: "adr = true\n"},
		{where: "docs/topic/deep/reference.md:3", body: "nested = true\n"},
		{where: "site/content/docs/topic/public.md:1", body: "public = true\n"},
	}, blocks, "блоки только из корневых Markdown и деревьев документации, с путём и строкой")
}

func TestReadTOMLBlocksRefusesMissingDocsDirectory(t *testing.T) {
	for _, present := range []string{"docs", "site/content/docs"} {
		t.Run(present, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, present), 0o700))
			_, err := readTOMLBlocks(root)
			missing := "docs"
			if present == "docs" {
				missing = "site/content/docs"
			}
			require.ErrorIsf(t, err, os.ErrNotExist, "отсутствие %s не должно скрывать примеры", missing)
			assert.ErrorContainsf(t, err, filepath.FromSlash(missing), "ошибка называет отсутствующий каталог")
		})
	}
}

func TestEveryTOMLBlockOfDocumentationPassesConfig(t *testing.T) {
	blocks, err := readTOMLBlocks(filepath.Join("..", ".."))
	require.NoErrorf(t, err, "чтение блоков TOML из документации")
	require.GreaterOrEqualf(t, len(blocks), 6, "блоков ```toml найдено %d — разбор документов сломался", len(blocks))

	for _, block := range blocks {
		t.Run(block.where, func(t *testing.T) {
			src := block.body
			var configPath string
			switch {
			case strings.HasPrefix(src, fragmentMark):
				src = completeFragment(t, src)
				configPath = writeConfig(t, src)
			case strings.HasPrefix(src, confDMark):
				configPath = writeConfD(t, src)
			case strings.HasPrefix(src, tenantsDMark):
				configPath = writeTenantsD(t, src)
			default:
				configPath = writeWithTenantFile(t, src)
			}
			var doc struct {
				Listener []struct {
					TLS map[string]any `toml:"tls"`
				} `toml:"listener"`
				Tenant []struct {
					ID                string `toml:"id"`
					Key               string `toml:"key"`
					KeyFile           string `toml:"key_file"`
					PublishAuth       string `toml:"publish_auth"`
					PublishSecret     string `toml:"publish_secret"`
					PublishSecretFile string `toml:"publish_secret_file"`
				} `toml:"tenant"`
			}
			_, err := toml.Decode(src, &doc)
			require.NoErrorf(t, err, "блок %s обязан быть TOML:\n%s", block.where, src)

			for _, tn := range doc.Tenant {
				assert.Emptyf(
					t,
					tn.Key,
					"блок %s показывает значение ключа арендатора %q — ключ задаётся переменной",
					block.where,
					tn.ID,
				)
				assert.Emptyf(t, tn.PublishSecret,
					"блок %s показывает значение секрета публикации арендатора %q — секрет задаётся переменной "+
						"или файлом", block.where, tn.ID)
				name := strings.ToUpper(strings.NewReplacer(".", "_", "-", "_").Replace(tn.ID))
				// Путь key_file из примера заменяется временным: вместе с _KEY он недопустим.
				key := "ключ-арендатора-" + tn.ID
				if tn.KeyFile != "" {
					file := filepath.Join(t.TempDir(), "sign-key")
					require.NoErrorf(t, os.WriteFile(file, []byte(key+"\n"), 0o600), "файл ключа %s", tn.ID)
					t.Setenv("BSPUSH_TENANT_"+name+"_KEY_FILE", file)
				} else {
					t.Setenv("BSPUSH_TENANT_"+name+"_KEY", key)
				}
				// Путь секрета из примера заменяется временным файлом теста.
				secret := "publish-secret-of-" + name + "-0123456789abcdef"
				switch {
				case tn.PublishSecretFile != "":
					file := filepath.Join(t.TempDir(), "publish-secret")
					require.NoErrorf(t, os.WriteFile(file, []byte(secret+"\n"), 0o600), "файл секрета %s", tn.ID)
					t.Setenv("BSPUSH_TENANT_"+name+"_PUBLISH_SECRET_FILE", file)
				case tn.PublishAuth == "basic":
					t.Setenv("BSPUSH_TENANT_"+name+"_PUBLISH_SECRET", secret)
				}
			}
			for i, l := range doc.Listener {
				if l.TLS != nil {
					cert, key := tlsFiles(t)
					t.Setenv(fmt.Sprintf("BSPUSH_LISTENER_%d_TLS_CERT_FILE", i), cert)
					t.Setenv(fmt.Sprintf("BSPUSH_LISTENER_%d_TLS_KEY_FILE", i), key)
				}
			}
			var out, errOut bytes.Buffer

			code := run([]string{"config", "-config", configPath}, &out, &errOut)

			assert.Zerof(t, code, "блок %s не проходит config:\n%s\nstderr: %s", block.where, src, errOut.String())
		})
	}
}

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

func writeConfD(t *testing.T, src string) string {
	t.Helper()
	mainSrc := completeFragment(t, "include = [\"conf.d/*.toml\"]\n")
	t.Setenv("BSPUSH_TENANT_DEFAULT_KEY", "ключ-арендатора-default")
	var frag struct {
		Server struct {
			CloudMode bool `toml:"cloud_mode"`
		} `toml:"server"`
	}
	_, err := toml.Decode(src, &frag)
	require.NoErrorf(t, err, "фрагмент обязан быть TOML:\n%s", src)
	if frag.Server.CloudMode {
		mainSrc = strings.Replace(mainSrc, `id = "default"`,
			"id = \"default\"\nclient_id = \"0123456789abcdef0123456789abcdef\"", 1)
	}
	return writeIncluded(t, src, "conf.d", mainSrc)
}

func writeTenantsD(t *testing.T, src string) string {
	t.Helper()
	var frag struct {
		Tenant []struct {
			ClientID string `toml:"client_id"`
		} `toml:"tenant"`
	}
	_, err := toml.Decode(src, &frag)
	require.NoErrorf(t, err, "блок арендаторов обязан быть TOML:\n%s", src)
	first, _, _ := strings.Cut(src, "\n")
	cloud := strings.Contains(first, "облачный")
	for _, tn := range frag.Tenant {
		cloud = cloud || cloudClientIDRe.MatchString(tn.ClientID)
	}
	mainSrc := fmt.Sprintf("[store]\ndsn = %q\n[tenants]\ninclude = [\"tenants.d/*.toml\"]\n",
		filepath.Join(t.TempDir(), "store.db"))
	if cloud {
		mainSrc = "[server]\ncloud_mode = true\n" + mainSrc
	}
	return writeIncluded(t, src, "tenants.d", mainSrc)
}

var cloudClientIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

func writeWithTenantFile(t *testing.T, src string) string {
	t.Helper()
	var doc struct {
		Include []string `toml:"include"`
		Tenants struct {
			Include []string `toml:"include"`
		} `toml:"tenants"`
		Tenant []map[string]any `toml:"tenant"`
	}
	_, err := toml.Decode(src, &doc)
	require.NoErrorf(t, err, "блок обязан быть TOML:\n%s", src)
	if len(doc.Tenants.Include) == 0 || len(doc.Tenant) > 0 {
		return writeConfig(t, src)
	}
	mainPath := writeConfig(t, src)
	root := filepath.Dir(mainPath)
	for _, pattern := range append(doc.Include, doc.Tenants.Include...) {
		require.Falsef(t, path.IsAbs(pattern), "шаблон блока %q — относительный, как у conffile", pattern)
		require.NoErrorf(
			t,
			os.MkdirAll(filepath.Join(root, filepath.FromSlash(path.Dir(pattern))), 0o750),
			"каталог %s",
			pattern,
		)
	}
	tenantFile := filepath.Join(root, filepath.FromSlash(path.Dir(doc.Tenants.Include[0])), "default.toml")
	require.NoErrorf(t, os.WriteFile(tenantFile, []byte("[[tenant]]\nid = \"default\"\n"), 0o600), "портал default")
	t.Setenv("BSPUSH_TENANT_DEFAULT_KEY", "ключ-арендатора-default")
	return mainPath
}

func writeIncluded(t *testing.T, src, dir, mainSrc string) string {
	t.Helper()
	first, _, _ := strings.Cut(src, "\n")
	name, _, _ := strings.Cut(strings.TrimPrefix(first, "# "), " ")
	matched, err := path.Match(dir+"/*.toml", name)
	require.Truef(t, err == nil && matched, "метка %q называет не файл %s/*.toml", first, dir)

	root := t.TempDir()
	mainPath := filepath.Join(root, "config.toml")
	require.NoErrorf(t, os.WriteFile(mainPath, []byte(mainSrc), 0o600), "основной файл")
	require.NoErrorf(t, os.MkdirAll(filepath.Join(root, dir), 0o750), "каталог %s", dir)
	file := filepath.Join(root, filepath.FromSlash(name))
	require.NoErrorf(t, os.WriteFile(file, []byte(src), 0o600), "файл %s", name)
	return mainPath
}
