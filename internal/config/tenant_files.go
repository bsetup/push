package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Файлы арендаторов (FR-56, ADR-0068) — по образцу pool.d php-fpm: имя файла
// ничего не значит, в файле один или несколько [[tenant]] с явным id и ничего,
// кроме них. Их включает [tenants] include, а их арендаторы дописываются после
// арендаторов основного файла и проходят те же правила: каждый файл строго
// разбирается сам, массивы [[tenant]] дописываются к массиву слитой
// конфигурации, и собранное проходит один разбор (encodeMerged) — enabled =
// true по умолчанию и учёт собственных лимитов достаются им без особых
// случаев.

// origin — откуда арендатор: файл, его объявивший, и объявлен ли он файлом
// арендаторов, а не основным.
type origin struct {
	file       string
	tenantFile bool
}

// Origin — файл, объявивший арендатора: основной или файл арендаторов, путём,
// как его называют сообщения загрузки (у Load — абсолютным). У конфигурации
// из Parse — пусто: файлов у неё нет.
func (t Tenant) Origin() string { return t.origin.file }

// errTenantsIncludeWithoutFiles — tenants.include в содержимом, разобранном
// без файловой системы: файлы арендаторов читать неоткуда, а молча
// пропущенный tenants.include оставил бы конфигурацию без их арендаторов.
var errTenantsIncludeWithoutFiles = errors.New(
	"tenants.include: файлы арендаторов читает только загрузка файла конфигурации, а разбор содержимого их не видит")

// appendTenantFiles дописывает к массиву [[tenant]] собранного base
// арендаторов файлов tenants.include и снимает сам tenants.include: он
// действует слитым значением, которое мог переопределить фрагмент, а
// относительный шаблон отсчитывается от каталога основного файла name, в
// каком бы файле он ни стоял. from — файл, задавший действующее значение:
// отказ шаблона называет его. Файлы арендаторов по порядку шаблонов, файлы
// шаблона — по возрастанию имени; арендаторы основного файла — первыми.
//
// Файлы арендаторов разбираются только при source = "config" и "both". При
// "sql" арендаторов даёт только таблица: разобранный файл с пустым ключом
// (например, tenants.d/default.toml образа Docker) отказывал бы старту ради
// арендатора, который не действует (ADR-0068). Отказы шаблонов действуют и
// тогда, а о найденных файлах приходит одно предупреждение. Негодный source
// отвергает валидатор: файлы ради него не разбираются.
func (l loader) appendTenantFiles(read *merged, base map[string]any, name, from, source string) error {
	patterns, _ := tenantsInclude(base)
	if tenants, ok := base["tenants"].(map[string]any); ok {
		delete(tenants, "include")
	}
	read.tenantsInclude = patterns

	tenants := tenantTables(base["tenant"])
	inMain := len(tenants)
	for range inMain {
		read.origins = append(read.origins, origin{file: l.show(name)})
	}
	paths, warnings, err := l.expand(name, tenantsIncludeKey, patterns)
	read.warnings = append(read.warnings, warnings...)
	if err != nil {
		return fmt.Errorf("%s: %w", l.show(from), err)
	}
	shown := make([]string, len(paths))
	for i, p := range paths {
		shown[i] = l.show(p)
		// Фрагмент файлом арендаторов не бывает. Фрагмент с [[tenant]] (файл
		// портала в conf.d) отказывает раньше, ещё фрагментом (fragmentKeys);
		// здесь ловится фрагмент без арендаторов: с общей настройкой он
		// отказал бы файлом арендаторов по непонятной причине, а пустой встал
		// бы в Files дважды.
		if slices.Contains(read.files, shown[i]) {
			return fmt.Errorf("%s: tenants.include: файл %s уже подключён include — один файл не бывает и "+
				"фрагментом, и файлом арендаторов", l.show(from), shown[i])
		}
	}
	if source != TenantSourceConfig && source != TenantSourceBoth {
		if source == TenantSourceSQL && len(paths) > 0 {
			read.warnings = append(read.warnings, fmt.Sprintf("файлы арендаторов не действуют при "+
				"tenants.source = \"sql\": %s; уберите их или задайте [tenants] include = [] во фрагменте",
				strings.Join(shown, ", ")))
		}
		return nil
	}
	for _, p := range paths {
		table, _, err := l.table(p, true)
		if err != nil {
			return err
		}
		if err = tenantFileKeys(table); err != nil {
			return fmt.Errorf("%s: %w", l.show(p), err)
		}
		own := tenantTables(table["tenant"])
		tenants = append(tenants, own...)
		for range own {
			read.origins = append(read.origins, origin{file: l.show(p), tenantFile: true})
		}
		read.files = append(read.files, l.show(p))
	}
	if len(tenants) > inMain {
		base["tenant"] = tenants
	}
	return nil
}

// tenantsSource — действующий tenants.source собранного base: переменная
// окружения сильнее значения файлов, как её затем наложит applyEnv. Нужен до
// сборки — от него зависит, читать ли файлы арендаторов.
func tenantsSource(base map[string]any, getenv func(string) (string, bool)) string {
	if v, ok := getenv(envName("tenants", "source")); ok {
		return v
	}
	if tenants, ok := base["tenants"].(map[string]any); ok {
		if source, ok := tenants["source"].(string); ok {
			return source
		}
	}
	return defaults().Tenants.Source
}

// tenantsInclude — шаблоны tenants.include таблицы файла и задан ли ключ.
// Строгий разбор файла (decode) уже проверил, что это список строк.
func tenantsInclude(table map[string]any) ([]string, bool) {
	tenants, ok := table["tenants"].(map[string]any)
	if !ok {
		return nil, false
	}
	value, ok := tenants["include"].([]any)
	if !ok {
		return nil, false
	}
	patterns := make([]string, 0, len(value))
	for _, v := range value {
		s, _ := v.(string)
		patterns = append(patterns, s)
	}
	return patterns, true
}

// tenantTables — элементы массива tenant таблицы файла. Разбор в карту даёт
// []map[string]any для [[tenant]] и []any для записи tenant = [{ … }];
// строгий разбор файла (decode) уже проверил, что элементы — таблицы.
func tenantTables(value any) []map[string]any {
	switch list := value.(type) {
	case []map[string]any:
		return list
	case []any:
		tables := make([]map[string]any, 0, len(list))
		for _, v := range list {
			if t, ok := v.(map[string]any); ok {
				tables = append(tables, t)
			}
		}
		return tables
	}
	return nil
}

// tenantFileKeys отвергает в файле арендаторов всё, кроме [[tenant]]: общая
// настройка в нём действовала бы на все порталы из файла, который правили
// ради одного. Если её же задаёт основной файл или фрагмент, подмена прошла
// бы молча.
func tenantFileKeys(table map[string]any) error {
	var extra []string
	for key := range table {
		if key != "tenant" {
			extra = append(extra, key)
		}
	}
	if len(extra) == 0 {
		return nil
	}
	slices.Sort(extra)
	return fmt.Errorf("в файле арендаторов допустим только [[tenant]], а здесь ещё %s: общие настройки — "+
		"в основном файле или во фрагментах include (conf.d)", strings.Join(extra, ", "))
}
