package config

import (
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// baseMain — основной файл с include = ["conf.d/*.toml"], путём к базе и
// арендатором с ключом полной длины: предупреждений у него нет.
const baseMain = includeConfD + "[store]\ndsn = \"/tmp/s.db\"\n" + "[[tenant]]\nid = \"default\"\nkey = \"" + key32 + "\"\n"

// Фрагменты одного шаблона накладываются по возрастанию имени — байтово,
// без чисел: «10-» раньше «2-», а «2-» раньше «20-». Шаблоны — в порядке
// списка include: файлы второго шаблона накладываются после всех файлов
// первого, какими бы ни были их имена.
func TestIncludeOrderIsLexical(t *testing.T) {
	fsys := layout(
		"config.toml", "include = [\"conf.d/*.toml\", \"local.d/*.toml\"]\n"+baseMain[len(includeConfD):],
		"conf.d/10-a.toml", "[server]\ninstance_suffix = \"a\"\n[log]\nlevel = \"warn\"\n",
		"conf.d/2-b.toml", "[server]\ninstance_suffix = \"b\"\n",
		"conf.d/20-c.toml", "[server]\ninstance_suffix = \"c\"\n",
		"local.d/00-z.toml", "[log]\nlevel = \"debug\"\n",
	)

	cfg, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "фрагменты двух шаблонов: %v", err)
	assert.Equalf(t, []string{"conf.d/*.toml", "local.d/*.toml"}, cfg.Include, "include основного файла, как записан")
	assert.Equalf(t, []string{
		mainFile, etcDir + "conf.d/10-a.toml", etcDir + "conf.d/2-b.toml", etcDir + "conf.d/20-c.toml",
		etcDir + "local.d/00-z.toml",
	}, cfg.Files(), "порядок наложения: шаблоны по списку, файлы шаблона — по имени")
	assert.Equalf(t, "c", cfg.Server.InstanceSuffix, "последний по имени фрагмент conf.d — 20-c.toml")
	assert.Equalf(t, "debug", cfg.Log.Level, "local.d — после conf.d, хотя 00-z.toml раньше 10-a.toml по имени")
}

// Каталог фрагментов, в котором нет ни одного подходящего файла, — норма:
// так conf.d выглядит сразу после установки.
func TestIncludeGlobWithoutMatchesIsAccepted(t *testing.T) {
	for name, fsys := range map[string]fstest.MapFS{
		"пустой каталог": {
			mainFile:          {Data: []byte(baseMain)},
			etcDir + "conf.d": {Mode: fs.ModeDir | 0o750},
		},
		"только неподходящие имена": layout("config.toml", baseMain, "conf.d/README", "фрагменты — *.toml"),
	} {
		t.Run(name, func(t *testing.T) {
			cfg, warnings, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.NoErrorf(t, err, "шаблон без совпадений не отказ: %v", err)
			assert.Emptyf(t, warnings, "предупреждать не о чем: %q", warnings)
			assert.Equalf(t, []string{mainFile}, cfg.Files(), "прочитан только основной файл")
		})
	}
}

// Каталога шаблона нет — предупреждение, а не отказ: контейнер без
// смонтированного каталога фрагментов обязан стартовать, а оператор —
// узнать, что фрагменты из него не читаются.
func TestMissingIncludeDirectoryIsWarned(t *testing.T) {
	cfg, warnings, err := LoadFS(layout("config.toml", baseMain), mainFile, noEnv, nil)

	require.NoErrorf(t, err, "отсутствующий каталог шаблона не отказ: %v", err)
	require.Lenf(t, warnings, 1, "одно предупреждение о каталоге: %q", warnings)
	assert.Containsf(t, warnings[0], `каталога etc/bsetup-pushd/conf.d из include "conf.d/*.toml" нет`,
		"предупреждение называет каталог и шаблон: %q", warnings[0])
	assert.Equalf(t, []string{mainFile}, cfg.Files(), "прочитан только основной файл")
}

// literalMain — основной файл, включающий extra.toml буквально.
const literalMain = "include = [\"extra.toml\"]\n" + "[store]\ndsn = \"/tmp/s.db\"\n" +
	"[[tenant]]\nid = \"default\"\nkey = \"" + key32 + "\"\n"

// Файл, названный буквально, ждут: нет его — отказ, а не тихая
// конфигурация без него.
func TestLiteralIncludeMustExist(t *testing.T) {
	_, _, err := LoadFS(layout("config.toml", literalMain), mainFile, noEnv, nil)

	require.Errorf(t, err, "буквальный путь без файла обязан отвергаться")
	assert.Containsf(t, err.Error(), mainFile+`: include "extra.toml": файла etc/bsetup-pushd/extra.toml нет`,
		"отказ называет основной файл, шаблон и путь: %v", err)
}

// Буквальный путь — тот же фрагмент, что найденный шаблоном: имени *.toml
// он не требует и накладывается на основной файл.
func TestLiteralIncludeIsApplied(t *testing.T) {
	fsys := layout("config.toml", literalMain, "extra.toml", "[log]\nlevel = \"warn\"\n")

	cfg, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "буквальный путь с файлом: %v", err)
	assert.Equalf(t, "warn", cfg.Log.Level, "буквальный фрагмент наложен")
}

// Каталог вместо файла в буквальном пути — отказ с подсказкой: файлы
// каталога включает шаблон.
func TestLiteralIncludeOfDirectoryIsRefused(t *testing.T) {
	fsys := layout("config.toml", literalMain, "extra.toml/a.toml", "")

	_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.Errorf(t, err, "каталог вместо файла обязан отвергаться")
	assert.Containsf(t, err.Error(), `etc/bsetup-pushd/extra.toml — каталог: файлы каталога включает шаблон`,
		"отказ называет каталог и выход: %v", err)
}

// Подстановка — только в имени файла: каталог шаблона пишется буквально,
// иначе о его отсутствии нельзя было бы предупредить, а набор файлов зависел
// бы от каталогов, о которых оператор не думал. Шаблон, который path.Match не
// разбирает, — тоже отказ.
func TestWildcardOutsideFileNameIsRefused(t *testing.T) {
	for pattern, want := range map[string]string{
		"*/a.toml":           "подстановка допустима только в имени файла",
		"conf.?/a.toml":      "подстановка допустима только в имени файла",
		"conf.d/[ab]/a.toml": "подстановка допустима только в имени файла",
		"conf.d/[.toml":      "шаблон не разбирается",
		"":                   "пустой шаблон",
	} {
		t.Run(pattern, func(t *testing.T) {
			main := "include = [\"" + pattern + "\"]\n" + baseMain[len(includeConfD):]

			_, _, err := LoadFS(layout("config.toml", main, "conf.d/a.toml", ""), mainFile, noEnv, nil)

			require.Errorf(t, err, "шаблон %q обязан отвергаться", pattern)
			assert.Containsf(t, err.Error(), want, "отказ называет причину: %v", err)
			assert.Containsf(t, err.Error(), `include "`+pattern+`"`, "отказ называет шаблон: %v", err)
		})
	}
}

// Скрытые файлы редакторов (.name.swp, .hidden.toml) и копии dpkg
// (.dpkg-old, .dpkg-dist) слоями не становятся: первые отсеивает точка в
// начале имени, вторые — шаблон *.toml.
func TestDotfilesAndNonTOMLAreNotIncluded(t *testing.T) {
	broken := "[log]\nlevel = \"error\"\n"
	fsys := layout(
		"config.toml", baseMain,
		"conf.d/a.toml", "[log]\nlevel = \"warn\"\n",
		"conf.d/.hidden.toml", broken,
		"conf.d/.a.toml.swp", broken,
		"conf.d/a.toml.dpkg-old", broken,
		"conf.d/a.toml~", broken,
		"conf.d/README", broken,
	)

	cfg, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "каталог с посторонними файлами: %v", err)
	assert.Equalf(t, []string{mainFile, etcDir + "conf.d/a.toml"}, cfg.Files(), "прочитан один фрагмент")
	assert.Equalf(t, "warn", cfg.Log.Level, "уровень — из a.toml, посторонние файлы не наложены")
}

// Шаблон, совпавший с каталогом, не с обычным файлом или со ссылкой в
// никуда, — отказ: молча пропущенное совпадение скрыло бы ошибку раскладки.
func TestIncludeMatchingNonRegularFileIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		entry *fstest.MapFile
		want  string
	}{
		"каталог":           {&fstest.MapFile{Mode: fs.ModeDir | 0o750}, "etc/bsetup-pushd/conf.d/x.toml — каталог"},
		"именованный канал": {&fstest.MapFile{Mode: fs.ModeNamedPipe | 0o600}, "etc/bsetup-pushd/conf.d/x.toml — не обычный файл"},
		"ссылка в никуда": {&fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte("missing.toml")},
			"etc/bsetup-pushd/conf.d/x.toml — ссылка на файл, которого нет"},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", baseMain)
			fsys[etcDir+"conf.d/x.toml"] = c.entry

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "совпадение с «%s» обязано отвергаться", name)
			assert.Containsf(t, err.Error(), c.want, "отказ называет путь и причину: %v", err)
		})
	}
}

// Файл, найденный двумя шаблонами, и сам основной файл — отказ: слой,
// наложенный второй раз, менял бы порядок незаметно для читающего список.
func TestIncludeOfTheSameFileTwiceIsRefused(t *testing.T) {
	rest := baseMain[len(includeConfD):]
	for name, c := range map[string]struct{ include, want string }{
		"два шаблона": {`["conf.d/*.toml", "conf.d/a.toml"]`,
			`include "conf.d/a.toml": файл etc/bsetup-pushd/conf.d/a.toml уже включён шаблоном "conf.d/*.toml"`},
		"основной файл": {`["*.toml"]`, `include "*.toml": основной файл не включается сам в себя`},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", "include = "+c.include+"\n"+rest, "conf.d/a.toml", "")

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "%s обязан отвергаться", name)
			assert.Containsf(t, err.Error(), c.want, "отказ называет шаблоны и файл: %v", err)
		})
	}
}

// Порядок слоёв задаёт один список — include основного файла: фрагмент
// других файлов не включает.
func TestIncludeInsideFragmentIsRefused(t *testing.T) {
	fsys := layout(
		"config.toml", baseMain,
		"conf.d/a.toml", "include = [\"more.d/*.toml\"]\n",
		"conf.d/more.d/b.toml", "",
	)

	_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.Errorf(t, err, "include во фрагменте обязан отвергаться")
	assert.Containsf(t, err.Error(), etcDir+"conf.d/a.toml: include допустим только в основном файле",
		"отказ называет фрагмент и причину: %v", err)
}

// Арендаторы объявляются в основном файле или в файлах арендаторов: массив
// [[tenant]] из фрагмента заменил бы арендаторов основного файла целиком, и
// порталы пропали бы из-за файла, который правили ради другой настройки.
// Частая причина — файл портала в conf.d, подключённый и include, и
// tenants.include: отказ подсказывает убрать его из include.
func TestTenantArrayInFragmentIsRefused(t *testing.T) {
	for name, fragment := range map[string]string{
		"[[tenant]]":    "[[tenant]]\nid = \"other\"\nkey = \"" + key32 + "\"\nhosts = [\"other.example\"]\n",
		"пустой массив": "tenant = []\n",
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", baseMain, "conf.d/portals.toml", fragment)

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "арендаторы во фрагменте обязаны отвергаться")
			assert.Containsf(t, err.Error(), etcDir+"conf.d/portals.toml: [[tenant]] во фрагменте не допускается",
				"отказ называет фрагмент: %v", err)
			assert.Containsf(t, err.Error(), "арендаторы — в основном файле или в файлах [tenants] include (tenants.d); "+
				"если это файл арендаторов — уберите его из include", "отказ называет выход: %v", err)
		})
	}
}

// Каждый файл разбирается строго сам по себе, и отказ называет файл: в
// слитой конфигурации номер строки и сам файл уже не найти.
func TestFragmentErrorsNameTheFile(t *testing.T) {
	for name, c := range map[string]struct{ fragment, want string }{
		"синтаксис":        {"[server\n", "разбор TOML"},
		"неизвестный ключ": {"[server]\nnope = 1\n", "неизвестные ключи в конфигурации: server.nope"},
		"тип значения":     {"[limits]\nmax_payload = \"big\"\n", "max_payload"},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", baseMain, "conf.d/50-bad.toml", c.fragment)

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "фрагмент с дефектом «%s» обязан отвергаться", name)
			assert.Containsf(t, err.Error(), etcDir+"conf.d/50-bad.toml: ", "отказ называет фрагмент: %v", err)
			assert.Containsf(t, err.Error(), c.want, "отказ называет причину: %v", err)
		})
	}
}

// Отказ разбора основного файла тоже называет файл: с фрагментами основной
// файл — один из нескольких.
func TestMainFileErrorsNameTheFile(t *testing.T) {
	_, _, err := LoadFS(layout("config.toml", "[server\n"), mainFile, noEnv, nil)

	require.Errorf(t, err, "битый основной файл обязан отвергаться")
	assert.Containsf(t, err.Error(), mainFile+": разбор TOML", "отказ называет основной файл: %v", err)
}
