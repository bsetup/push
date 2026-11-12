// Command sbom приводит SBOM CycloneDX выпуска к воспроизводимому виду и
// читает из него то, что сверяет самопроверка выпуска (финальная проверка,
// Ф-В6; ADR-0047, поправка 2026-10-23):
//
//	go run ./scripts/sbom normalize <файл.cdx.json>...   # на месте: без хешей генератора
//	go run ./scripts/sbom inspect <файл.cdx.json>        # «<версия> <os>/<arch>»
//
// cyclonedx-gomod пишет в metadata.tools хеши собственного бинаря, а тот
// ставится go install под ОС сборщика, без -trimpath, с путями его кеша
// модулей: SBOM одного тега на двух машинах — и даже на одной с другим
// GOMODCACHE — расходился ровно в этих хешах. normalize убирает их и не
// трогает больше ни байта: порядок ключей, отступ в два пробела и
// экранирование HTML — те же, что у генератора (encoding/json). Хеши
// компонентов — модулей сборки — и есть содержимое SBOM, они остаются.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "использование: sbom normalize <файл>... | sbom inspect <файл>")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "normalize":
		for _, path := range os.Args[2:] {
			if err := normalizeFile(path); err != nil {
				fmt.Fprintf(os.Stderr, "sbom: %s: %v\n", path, err)
				os.Exit(1)
			}
		}
	case "inspect":
		body, err := os.ReadFile(os.Args[2]) //nolint:gosec // G703: путь — аргумент разработчика (Makefile, выпуск)
		if err == nil {
			var line string
			if line, err = inspect(body); err == nil {
				fmt.Println(line)
				return
			}
		}
		fmt.Fprintf(os.Stderr, "sbom: %s: %v\n", os.Args[2], err)
		os.Exit(1)
	default:
		fmt.Fprintf(os.Stderr, "sbom: неизвестная подкоманда %q: normalize или inspect\n", os.Args[1])
		os.Exit(2)
	}
}

func normalizeFile(path string) error {
	body, err := os.ReadFile(path) //nolint:gosec // G304: путь к SBOM задаёт make
	if err != nil {
		return err
	}
	out, err := normalize(body)
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o644) //nolint:gosec // G306: SBOM выпуска публичен по назначению
}

// normalize — SBOM без хешей генератора: metadata.tools[].hashes (форма
// массива) и metadata.tools.components[].hashes (объектная форма CycloneDX
// 1.5 и новее).
func normalize(in []byte) ([]byte, error) {
	root, err := decode(in)
	if err != nil {
		return nil, err
	}
	if metadata, ok := root.get("metadata").(object); ok {
		tools := metadata.get("tools")
		if form, ok := tools.(object); ok {
			tools = form.get("components")
		}
		if list, ok := tools.([]any); ok {
			for i, tool := range list {
				if o, ok := tool.(object); ok {
					list[i] = o.without("hashes")
				}
			}
		}
	}

	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(root); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// inspect — версия основного компонента и платформа сборки из его свойств
// cdx:gomod:build:env:GOOS и GOARCH.
func inspect(in []byte) (string, error) {
	root, err := decode(in)
	if err != nil {
		return "", err
	}
	metadata, _ := root.get("metadata").(object)
	component, _ := metadata.get("component").(object)
	version, _ := component.get("version").(string)
	env := map[string]string{}
	properties, _ := component.get("properties").([]any)
	for _, p := range properties {
		o, _ := p.(object)
		name, _ := o.get("name").(string)
		value, _ := o.get("value").(string)
		env[name] = value
	}
	goos, goarch := env["cdx:gomod:build:env:GOOS"], env["cdx:gomod:build:env:GOARCH"]
	if version == "" || goos == "" || goarch == "" {
		return "", errors.New("у основного компонента нет версии или платформы сборки (GOOS, GOARCH)")
	}
	return version + " " + goos + "/" + goarch, nil
}

// decode разбирает SBOM, сохраняя порядок ключей; не CycloneDX — отказ.
func decode(in []byte) (object, error) {
	dec := json.NewDecoder(bytes.NewReader(in))
	dec.UseNumber()
	value, err := parse(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("после документа JSON — лишние данные")
	}
	root, ok := value.(object)
	if !ok || root.get("bomFormat") != "CycloneDX" {
		return nil, errors.New("не SBOM CycloneDX: нет bomFormat = CycloneDX")
	}
	return root, nil
}
