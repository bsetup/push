package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeArchive — архив OCI в форме, которую пишет buildx: index.json со ссылкой
// на индекс платформ, по манифесту, конфигурации и слою на каждую.
type fakeArchive struct {
	blobs map[string][]byte
}

func (a *fakeArchive) put(body []byte) descriptor {
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	a.blobs[digest] = body
	return descriptor{Digest: digest, Size: int64(len(body))}
}

func layerWith(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		require.NoError(
			t,
			tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}),
		)
		_, err := tw.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return raw.Bytes()
}

func buildArchive(t *testing.T, binaries map[string]string) string {
	t.Helper()
	a := &fakeArchive{blobs: map[string][]byte{}}

	var platforms []descriptor
	for _, arch := range []string{"amd64", "arm64"} {
		cfg, err := json.Marshal(map[string]any{"architecture": arch, "os": "linux", "config": map[string]any{
			"Labels": map[string]string{
				"org.opencontainers.image.version":  "1.0.0-rc.1",
				"org.opencontainers.image.revision": "abc",
			},
		}})
		require.NoErrorf(t, err, "конфиг образа обязан кодироваться")
		layer := a.put(layerWith(t, map[string]string{"usr/bin/bsetup-pushd": binaries[arch], "etc/x": "y"}))
		layer.MediaType = "application/vnd.oci.image.layer.v1.tar+gzip"
		config := a.put(cfg)
		config.MediaType = "application/vnd.oci.image.config.v1+json"
		man, err := json.Marshal(
			manifest{SchemaVersion: 2, MediaType: mediaManifest, Config: config, Layers: []descriptor{layer}},
		)
		require.NoErrorf(t, err, "манифест образа обязан кодироваться")
		d := a.put(man)
		d.MediaType = mediaManifest
		d.Platform = &platform{OS: "linux", Architecture: arch}
		platforms = append(platforms, d)
	}
	nested, err := json.Marshal(index{SchemaVersion: 2, MediaType: mediaIndex, Manifests: platforms})
	require.NoErrorf(t, err, "вложенный индекс обязан кодироваться")
	top := a.put(nested)
	top.MediaType = mediaIndex
	root, err := json.Marshal(index{SchemaVersion: 2, MediaType: mediaIndex, Manifests: []descriptor{top}})
	require.NoErrorf(t, err, "корневой индекс обязан кодироваться")

	path := filepath.Join(t.TempDir(), "oci.tar")
	f, err := os.Create(path)
	require.NoError(t, err)
	tw := tar.NewWriter(f)
	write := func(name string, body []byte) {
		require.NoError(
			t,
			tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}),
		)
		_, err := tw.Write(body)
		require.NoError(t, err)
	}
	write("oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`))
	write("index.json", root)
	for digest, body := range a.blobs {
		write("blobs/sha256/"+digest[len("sha256:"):], body)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, f.Close())
	return path
}

func TestInspectReportsLabelsAndBinaryOfEveryPlatform(t *testing.T) {
	archive := buildArchive(t, map[string]string{"amd64": "бинарь amd64", "arm64": "бинарь arm64"})

	images, err := inspect(archive)
	require.NoError(t, err)

	require.Lenf(t, images, 2, "две платформы манифеста")
	for _, img := range images {
		sum := sha256.Sum256([]byte("бинарь " + img.Arch))
		assert.Equalf(t, "linux", img.OS, "ОС платформы")
		assert.Equalf(t, "1.0.0-rc.1", img.Labels["org.opencontainers.image.version"], "метка версии %s", img.Arch)
		assert.Equalf(t, hex.EncodeToString(sum[:]), img.Binary, "sha256 бинаря %s — из слоя этой платформы", img.Arch)
	}
}

// Макет одной платформы: index.json ссылается единственным манифестом на
// запрошенную платформу, блобы архива лежат рядом, oci-layout сохранён. Макет
// нужен trivy: он не выбирает платформу из макета OCI (--platform на --input
// не действует).
func TestLayoutLeavesOnlyTheRequestedPlatform(t *testing.T) {
	archive := buildArchive(t, map[string]string{"amd64": "a", "arm64": "b"})
	out := filepath.Join(t.TempDir(), "layout")

	require.NoError(t, layout(archive, "linux/arm64", out))

	raw, err := os.ReadFile(filepath.Join(out, "index.json"))
	require.NoError(t, err)
	var idx index
	require.NoError(t, json.Unmarshal(raw, &idx))
	require.Lenf(t, idx.Manifests, 1, "в макете одна платформа: %s", raw)
	assert.Equalf(t, "arm64", idx.Manifests[0].Platform.Architecture, "платформа макета")
	assert.FileExistsf(t, filepath.Join(out, "blobs", "sha256", idx.Manifests[0].Digest[len("sha256:"):]),
		"манифест платформы лежит в макете")
	assert.FileExistsf(t, filepath.Join(out, "oci-layout"), "макет OCI обязан нести oci-layout")
}

func TestLayoutRefusesAbsentPlatform(t *testing.T) {
	archive := buildArchive(t, map[string]string{"amd64": "a", "arm64": "b"})

	err := layout(archive, "linux/riscv64", filepath.Join(t.TempDir(), "layout"))

	require.Errorf(t, err, "платформы нет в архиве")
	assert.Containsf(t, err.Error(), "linux/riscv64", "отказ называет платформу: %v", err)
}
