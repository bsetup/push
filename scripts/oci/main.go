// Command oci читает архив образа OCI, который собирает make package/oci
// (buildx --output type=oci, шаг 25):
//
//	go run ./scripts/oci inspect <архив>                     # по платформе: метки и sha256 бинаря
//	go run ./scripts/oci layout <архив> <os/arch> <каталог>  # макет OCI одной платформы
//
// inspect нужен проверке выпуска: версия образа и совпадение его бинаря с
// бинарём выпуска видны без запуска и без эмуляции чужой архитектуры
// (scripts/release.sh). layout — для trivy: из макета OCI с несколькими
// платформами он выбирает первую и флаг --platform не слушает, поэтому каждая
// платформа сканируется своим макетом (make scan/oci).
package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	mediaIndex    = "application/vnd.oci.image.index.v1+json"
	mediaManifest = "application/vnd.oci.image.manifest.v1+json"
	binaryPath    = "usr/bin/bsetup-pushd"
)

type platform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
}

type descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Platform    *platform         `json:"platform,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type index struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Manifests     []descriptor `json:"manifests"`
}

type manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Config        descriptor   `json:"config"`
	Layers        []descriptor `json:"layers"`
}

// image — то, что inspect сообщает о платформе.
type image struct {
	OS, Arch string
	Labels   map[string]string
	// Binary — sha256 файла usr/bin/bsetup-pushd в слоях платформы.
	Binary string
}

func main() {
	err := errors.New("использование: oci inspect <архив> | oci layout <архив> <os/arch> <каталог>")
	switch {
	case len(os.Args) == 3 && os.Args[1] == "inspect":
		var images []image
		if images, err = inspect(os.Args[2]); err == nil {
			for _, img := range images {
				fmt.Printf("%s/%s version=%s revision=%s binary=%s\n", img.OS, img.Arch,
					img.Labels["org.opencontainers.image.version"], img.Labels["org.opencontainers.image.revision"], img.Binary)
			}
		}
	case len(os.Args) == 5 && os.Args[1] == "layout":
		err = layout(os.Args[2], os.Args[3], os.Args[4])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "oci:", err)
		os.Exit(1)
	}
}

// readArchive — содержимое архива по именам файлов.
func readArchive(archive string) (map[string][]byte, error) {
	f, err := os.Open(archive) //nolint:gosec // G304: путь к архиву задаёт make
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	files := map[string][]byte{}
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, fmt.Errorf("архив %s: %w", archive, err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		files[path.Clean(h.Name)] = body
	}
}

func blob(files map[string][]byte, digest string, into any) error {
	name := "blobs/sha256/" + strings.TrimPrefix(digest, "sha256:")
	body, ok := files[name]
	if !ok {
		return fmt.Errorf("в архиве нет блоба %s", digest)
	}
	if into == nil {
		return nil
	}
	return json.Unmarshal(body, into)
}

// platforms — манифесты платформ: index.json ссылается на индекс платформ.
func platforms(files map[string][]byte) ([]descriptor, error) {
	var root index
	if err := json.Unmarshal(files["index.json"], &root); err != nil {
		return nil, fmt.Errorf("index.json: %w", err)
	}
	var out []descriptor
	for _, d := range root.Manifests {
		switch d.MediaType {
		case mediaManifest:
			out = append(out, d)
		case mediaIndex:
			var nested index
			if err := blob(files, d.Digest, &nested); err != nil {
				return nil, err
			}
			out = append(out, nested.Manifests...)
		}
	}
	return out, nil
}

func inspect(archive string) ([]image, error) {
	files, err := readArchive(archive)
	if err != nil {
		return nil, err
	}
	descs, err := platforms(files)
	if err != nil {
		return nil, err
	}

	var images []image
	for _, d := range descs {
		if d.Platform == nil {
			return nil, fmt.Errorf("манифест %s без платформы", d.Digest)
		}
		var m manifest
		if err := blob(files, d.Digest, &m); err != nil {
			return nil, err
		}
		var cfg struct {
			Config struct {
				Labels map[string]string `json:"Labels"`
			} `json:"config"`
		}
		if err := blob(files, m.Config.Digest, &cfg); err != nil {
			return nil, err
		}
		img := image{OS: d.Platform.OS, Arch: d.Platform.Architecture, Labels: cfg.Config.Labels}
		for _, l := range m.Layers {
			sum, err := fileInLayer(files["blobs/sha256/"+strings.TrimPrefix(l.Digest, "sha256:")], binaryPath)
			if err != nil {
				return nil, fmt.Errorf("слой %s: %w", l.Digest, err)
			}
			if sum != "" {
				img.Binary = sum
			}
		}
		images = append(images, img)
	}
	return images, nil
}

// fileInLayer — sha256 файла в слое tar+gzip или пустая строка, если его нет.
func fileInLayer(layer []byte, name string) (string, error) {
	gz, err := gzip.NewReader(strings.NewReader(string(layer)))
	if err != nil {
		return "", err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if path.Clean(h.Name) != name {
			continue
		}
		sum := sha256.New()
		if _, err := io.Copy(sum, tr); err != nil { //nolint:gosec // G110: слой собран нами же
			return "", err
		}
		return hex.EncodeToString(sum.Sum(nil)), nil
	}
}

// layout раскладывает архив в каталог макета OCI, оставляя в index.json одну
// платформу.
func layout(archive, want, out string) error {
	files, err := readArchive(archive)
	if err != nil {
		return err
	}
	descs, err := platforms(files)
	if err != nil {
		return err
	}
	var chosen *descriptor
	for i, d := range descs {
		if d.Platform != nil && d.Platform.OS+"/"+d.Platform.Architecture == want {
			chosen = &descs[i]
		}
	}
	if chosen == nil {
		return fmt.Errorf("платформы %s в архиве %s нет", want, archive)
	}

	for name, body := range files {
		if name == "index.json" {
			continue
		}
		dst := filepath.Join(out, filepath.FromSlash(name))
		// Макет читает trivy в контейнере от своего пользователя.
		if merr := os.MkdirAll(filepath.Dir(dst), 0o755); merr != nil { //nolint:gosec // G301: макет для trivy в контейнере
			return merr
		}
		if werr := os.WriteFile(dst, body, 0o644); werr != nil { //nolint:gosec // G306: макет для trivy в контейнере
			return werr
		}
	}
	root, err := json.Marshal(index{SchemaVersion: 2, MediaType: mediaIndex, Manifests: []descriptor{*chosen}})
	if err != nil {
		return err
	}
	// Права те же, что у файлов макета выше: его читает trivy от другого пользователя.
	return os.WriteFile(filepath.Join(out, "index.json"), root, 0o644) //nolint:gosec // G306: макет для trivy в контейнере
}
