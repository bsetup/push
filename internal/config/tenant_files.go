package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

type origin struct {
	file       string
	tenantFile bool
}

// Origin пуст для конфигурации из Parse, у которой нет файлов.
func (t Tenant) Origin() string { return t.origin.file }

var errTenantsIncludeWithoutFiles = errors.New(
	"tenants.include: файлы арендаторов читает только загрузка файла конфигурации, а разбор содержимого их не видит")

// При source=sql не читаем неиспользуемые файлы, чтобы они не отказали старту.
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

// Источник нужен до сборки: от него зависит чтение файлов арендаторов.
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

// Строгий decode уже проверил, что include — список строк.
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

// TOML даёт []map для [[tenant]], но []any для tenant = [{ … }].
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
