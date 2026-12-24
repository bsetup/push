package config

import (
	"bytes"
	"fmt"

	"github.com/BurntSushi/toml"
)

// Слияние массивов по индексу смешало бы поля разных слушателей (ADR-0068).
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

// Последовательный разбор в структуру переиспользовал бы элементы среза TOML.
func encodeMerged(table map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(table); err != nil {
		return nil, fmt.Errorf("сборка конфигурации из файлов: %w", err)
	}
	return buf.Bytes(), nil
}
