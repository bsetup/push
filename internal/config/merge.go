package config

import (
	"bytes"
	"fmt"

	"github.com/BurntSushi/toml"
)

// mergeTables накладывает фрагмент на собранное из файлов до него (ADR-0068):
// таблицы, в том числе встроенные, сливаются по ключам, а любое другое
// значение — скаляр и массив, включая массив таблиц вроде [[listener]], —
// заменяет прежнее целиком. Массив — целиком, потому что у его элементов нет
// имён: слитый по номеру [[listener]] собирал бы слушателя из двух файлов, и
// TLS слушателя основного файла доставался бы слушателю фрагмента.
func mergeTables(dst, src map[string]any) {
	for key, value := range src {
		sub, isTable := value.(map[string]any)
		have, wasTable := dst[key].(map[string]any)
		if isTable && wasTable {
			mergeTables(have, sub)
			continue
		}
		dst[key] = value
	}
}

// encodeMerged перекодирует слитые таблицы в TOML, и собранное проходит тот же
// разбор, что единственный файл: пресет режима узнаёт драйвер, заданный любым
// файлом, по метаданным разбора, а арендаторы получают enabled = true по
// умолчанию и учёт собственных лимитов. Разбирать файлы поочерёдно в одну
// структуру нельзя: разборщик переиспользует элементы среза, и слушатель
// фрагмента унаследовал бы поля слушателя основного файла с тем же номером.
func encodeMerged(table map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(table); err != nil {
		return nil, fmt.Errorf("сборка конфигурации из файлов: %w", err)
	}
	return buf.Bytes(), nil
}
