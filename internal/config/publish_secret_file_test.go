package config

import (
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// publishSecretPath — путь файла секрета публикации, как его монтируют Docker
// secrets.
const publishSecretPath = "/run/secrets/publish"

// basicMain — основной файл с единственным basic-арендатором default; extra —
// его ключи секрета.
func basicMain(extra string) string {
	return "[store]\ndsn = \"/tmp/s.db\"\n" + defaultTenant(key32) + "publish_auth = \"basic\"\n" + extra
}

// withPublishSecret кладёт в fsys файл секрета publishSecretPath.
func withPublishSecret(fsys fstest.MapFS, data string) fstest.MapFS {
	fsys[strings.TrimPrefix(publishSecretPath, "/")] = &fstest.MapFile{Data: []byte(data)}
	return fsys
}

// assembled — конфигурация основного файла src над fsys вместе с отказом её
// проверки. До шагов 5–6 basic и облачный режим отвергает заслон «не
// реализовано», и Parse и LoadFS такую конфигурацию не отдают вовсе; собранное
// отдаёт assemble.
func assembled(src string, fsys fs.FS, vars ...string) (Config, error) {
	cfg, _, err := assemble([]byte(src), env(vars...), nil, fsys)
	return cfg, err
}

// Секрет публикации задают значением, файлом или переменными — по правилам
// чтения key_file (ADR-0075, ADR-0069): файл читается при загрузке, после
// окружения, срезается один концевой перевод строки, путь остаётся в
// конфигурации. Ни файл, ни переменная отказа о себе не дают.
func TestPublishSecretComesFromFileAndEnv(t *testing.T) {
	for name, c := range map[string]struct {
		src  string
		file string
		vars []string
	}{
		"файл из конфигурации": {basicMain("publish_secret_file = \"" + publishSecretPath + "\"\n"), secretA + "\n", nil},
		"файл из переменной": {
			basicMain(""), secretA + "\r\n", []string{"BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET_FILE", publishSecretPath},
		},
		"значение из переменной": {basicMain(""), "", []string{"BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET", secretA}},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := fstest.MapFS{}
			if c.file != "" {
				fsys = withPublishSecret(fsys, c.file)
			}

			cfg, err := assembled(c.src, fsys, c.vars...)

			require.Lenf(t, cfg.TenantList, 1, "арендатор собран: %v", err)
			assert.Equalf(t, secretA, cfg.TenantList[0].PublishSecret, "секрет публикации — без перевода строки")
			if c.file != "" {
				assert.Equalf(t, publishSecretPath, cfg.TenantList[0].PublishSecretFile, "путь файла остаётся")
			}
			if err != nil {
				assert.NotContainsf(t, err.Error(), "publish_secret", "секрет принят без отказа о нём: %v", err)
			}
		})
	}
}

// Файл секрета, которого нет, который не прочитать или в котором секрет
// негоден, — отказ при загрузке с id и путём, без содержимого файла
// (NFR-22). Правила значения — свои, секрета публикации: знаки, которые
// rawurlencode портала оставляет как есть, и не короче 32 байт.
func TestPublishSecretFileIsRefusedWithoutContent(t *testing.T) {
	for name, c := range map[string]struct {
		file *fstest.MapFile // nil — файла нет
		want string
	}{
		"нет файла":     {nil, "файла нет"},
		"каталог":       {&fstest.MapFile{Mode: fs.ModeDir | 0o755}, "это каталог, а не файл секрета"},
		"пустой":        {&fstest.MapFile{}, "секрета в файле нет: файл пуст или в нём только перевод строки"},
		"вторая строка": {&fstest.MapFile{Data: []byte(secretA + "\n" + secretMarker + "\n")}, "в файле больше одной строки или символ \\r — секрет публикации записывается одной строкой"},
		"на байт больше 64 КиБ": {
			&fstest.MapFile{Data: []byte(strings.Repeat(secretMarker, maxKeyFileBytes)[:maxKeyFileBytes+1])},
			"файл больше 65536 байт — это не секрет публикации",
		},
		"31 байт":           {&fstest.MapFile{Data: []byte(secretMarker[:25] + "-12345\n")}, "секрет публикации короче 32 байт"},
		"недопустимый знак": {&fstest.MapFile{Data: []byte(secretMarker + "/" + secretA + "\n")}, "в секрете публикации допустимы латинские буквы, цифры"},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", basicMain("publish_secret_file = \""+publishSecretPath+"\"\n"))
			if c.file != nil {
				fsys[strings.TrimPrefix(publishSecretPath, "/")] = c.file
			}

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "негодный файл секрета обязан отвергаться")
			assert.Containsf(t, err.Error(), `арендатор "default": publish_secret_file = "`+publishSecretPath+`": `+c.want,
				"отказ называет арендатора, путь и причину: %v", err)
			assert.NotContainsf(t, err.Error(), secretMarker, "отказ цитирует содержимое файла: %v", err)
			assert.NotContainsf(t, err.Error(), "без секрета публикации", "второй отказ о том же секрете: %v", err)
		})
	}
}

// Значение и файл вместе — отказ, откуда бы ни пришло каждое: действующий
// секрет зависел бы от правила старшинства. Относительный путь — отказ без
// значения: на его месте бывает сам секрет. Parse файлов не читает и
// publish_secret_file отвергает, а не превращает в «секрета нет».
func TestPublishSecretFileRulesFollowKeyFile(t *testing.T) {
	for name, c := range map[string]struct {
		src   string
		vars  []string
		parse bool
		want  string
	}{
		"значение и файл вместе": {
			src:  basicMain("publish_secret_file = \"" + publishSecretPath + "\"\n"),
			vars: []string{"BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET", secretB},
			want: "publish_secret и publish_secret_file заданы вместе — секрет задаёт одно из двух; лишнее уберите " +
				"из файла или из окружения, а значение файла, не правя его, снимает переменная с пустым значением — " +
				"BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET= или BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET_FILE= (ADR-0075)",
		},
		"относительный путь": {
			src:  basicMain(""),
			vars: []string{"BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET_FILE", secretMarker + "-0123456789abcdef"},
			want: "publish_secret_file: путь не абсолютный (значение не показано — это может быть сам секрет, а ему " +
				"место в publish_secret)",
		},
		"Parse": {
			src: basicMain("publish_secret_file = \"" + publishSecretPath + "\"\n"), parse: true,
			want: "publish_secret_file: файл секрета читает только загрузка файла конфигурации",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			if c.parse {
				_, _, err = Parse([]byte(c.src), env(c.vars...))
			} else {
				fsys := withPublishSecret(layout("config.toml", c.src), secretA)
				_, _, err = LoadFS(fsys, mainFile, env(c.vars...), environ(c.vars...))
			}

			require.Errorf(t, err, "%s: конфигурация обязана отвергаться", name)
			assert.Containsf(t, err.Error(), `арендатор "default": `+c.want, "отказ называет причину и выход: %v", err)
			for _, secret := range []string{secretA, secretB, secretMarker} {
				assert.NotContainsf(t, err.Error(), secret, "отказ цитирует секрет: %v", err)
			}
			assert.NotContainsf(t, err.Error(), "без секрета публикации", "второй отказ о том же секрете: %v", err)
		})
	}
}
