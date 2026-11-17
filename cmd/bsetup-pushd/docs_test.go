package main

import (
	"bytes"
	"fmt"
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

// fragmentMark — первая строка блока ```toml, который показывает часть
// конфигурации, а не файл целиком. Такой блок дописывается к
// минимальной конфигурации и проверяется вместе с ней.
const fragmentMark = "# фрагмент"

// confDMark — начало первой строки блока ```toml, который показывает фрагмент
// conf.d целиком: за меткой до пробела — имя файла. Такой блок кладётся в
// conf.d рядом с минимальным основным файлом, включающим conf.d/*.toml, и
// проверяется через include — так, как его прочитает сервер (ADR-0068).
const confDMark = "# conf.d/"

// tenantsDMark — то же для файла арендаторов: блок кладётся в tenants.d
// рядом с минимальным основным файлом без арендаторов, включающим
// tenants.d/*.toml ключом [tenants] include (FR-56).
const tenantsDMark = "# tenants.d/"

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
// общеизвестным ключом. Поэтому каждый блок проходит саму подкоманду config:
// полный — как есть, фрагмент (первая строка «# фрагмент») — дописанным к
// минимальной конфигурации, фрагмент conf.d (первая строка
// «# conf.d/<имя>.toml») и файл арендаторов («# tenants.d/<имя>.toml») —
// файлом, который включает минимальная конфигурация. Файл облачного
// арендатора (слово «облачный» в первой строке или client_id из 32 знаков
// 0-9a-f) проходит config в облачном режиме.
// Значения ключей и секретов публикации в блоках нет вовсе: ключи
// арендаторов и секреты basic-арендаторов приходят переменными, как и
// задумано у шаблонов без ключа (ADR-0006, ADR-0075); пары TLS —
// самоподписанные, config их загружает (FR-51).
func TestEveryTOMLBlockOfDocumentationPassesConfig(t *testing.T) {
	blocks := tomlBlocks(t)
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
				// Секрет публикации — пароль Basic в адресе портала: значение,
				// переписанное из примера, открыло бы публикацию любому, кто
				// читал документ (ADR-0075).
				assert.Emptyf(t, tn.PublishSecret,
					"блок %s показывает значение секрета публикации арендатора %q — секрет задаётся переменной "+
						"или файлом", block.where, tn.ID)
				// Имя переменной — id в верхнем регистре, «.» и «-» — «_»
				// (ADR-0066); тест строит его сам, как оператор по документу.
				name := strings.ToUpper(strings.NewReplacer(".", "_", "-", "_").Replace(tn.ID))
				// Ключ из файла (key_file) блок называет путём, которого на машине
				// теста нет, и значения у блока нет: путь заменяет переменная
				// _KEY_FILE с файлом теста, а значение и файл вместе — отказ,
				// поэтому переменной _KEY у такого арендатора не будет.
				key := "ключ-арендатора-" + tn.ID
				if tn.KeyFile != "" {
					file := filepath.Join(t.TempDir(), "sign-key")
					require.NoErrorf(t, os.WriteFile(file, []byte(key+"\n"), 0o600), "файл ключа %s", tn.ID)
					t.Setenv("BSPUSH_TENANT_"+name+"_KEY_FILE", file)
				} else {
					t.Setenv("BSPUSH_TENANT_"+name+"_KEY", key)
				}
				// Секрет basic-арендатора приходит переменной — из допустимых
				// знаков, не короче 32 байт и свой у каждого, — а путь файла
				// секрета из блока переменная заменяет файлом теста: файла,
				// названного документом, на машине теста нет.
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

// writeConfD кладёт блок-фрагмент conf.d в каталог conf.d рядом с минимальной
// конфигурацией, которая его включает, и возвращает путь основного файла.
// Арендатор основного файла — default, ключ ему задаёт переменная.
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
		// Облачный режим без client_id у арендатора не стартует (ADR-0076), а
		// default основного файла — тот, что создаёт установка пакета, —
		// client_id не имеет: в облачном режиме его заменяют порталом с
		// хешем лицензии. Тест даёт ему любой хеш из 32 знаков, не DEMO.
		mainSrc = strings.Replace(mainSrc, `id = "default"`,
			"id = \"default\"\nclient_id = \"0123456789abcdef0123456789abcdef\"", 1)
	}
	return writeIncluded(t, src, "conf.d", mainSrc)
}

// writeTenantsD кладёт блок — файл арендаторов — в каталог tenants.d рядом с
// минимальной конфигурацией, которая его включает, и возвращает путь
// основного файла. Своих арендаторов у основного файла нет: конфигурация
// проходит config только с арендаторами блока, а их ключи задают переменные.
// Блок облачного арендатора — в первой строке слово «облачный» или у арендатора
// client_id из 32 знаков 0-9a-f — проходит config в облачном режиме: правила
// облачного арендатора (ключ не короче 32 байт, client_id не DEMO, id для
// префикса пути, без publish_auth) в обычном режиме не действуют, и без этого
// блок проверялся бы не теми правилами, по которым его прочтёт процесс.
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

// cloudClientIDRe — client_id облачного арендатора: хеш лицензии портала.
var cloudClientIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// writeWithTenantFile — основной файл, который берёт порталы из файлов
// [tenants] include и своих [[tenant]] не объявляет, как conffile пакета:
// рядом с ним, в каталоге первого шаблона, кладётся default.toml с порталом
// default — тот, что создаёт postinst, — а ключ ему задаёт переменная. Каталоги
// всех шаблонов заводятся: пустой каталог — норма установки. Иной блок
// пишется как есть; возвращается путь основного файла.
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

// writeIncluded кладёт блок файлом каталога dir — имя файла называет первая
// строка блока — рядом с основным файлом mainSrc и возвращает путь
// основного файла.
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
