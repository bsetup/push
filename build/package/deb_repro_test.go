package packaging

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// treeDigest — отпечаток дерева: путь, тип, права, mtime и содержимое каждой
// записи. Совпадение отпечатков двух раскладок — то, из чего dpkg-deb
// собирает одинаковые байты.
func treeDigest(t *testing.T, dest string) map[string]string {
	t.Helper()

	digest := map[string]string{}
	require.NoError(t, filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dest, path)
		entry := fmt.Sprintf("%s %d", info.Mode(), info.ModTime().Unix())
		if !d.IsDir() {
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(body)
			entry += " " + hex.EncodeToString(sum[:])
		}
		digest[rel] = entry
		return nil
	}))
	return digest
}

func shell(t *testing.T, script string) *exec.Cmd {
	t.Helper()
	return exec.Command("sh", "-c", script)
}

// mtime файлов дерева равен SOURCE_DATE_EPOCH, а не времени раскладки: иначе
// два запуска на одном коммите дают разные архивы dpkg-deb.
func TestStagedTreeIsStampedWithSourceDateEpoch(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	require.NoError(t, filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
		require.NoError(t, err)
		info, err := d.Info()
		require.NoError(t, err)
		assert.Equalf(t, int64(testSourceDateEpoch), info.ModTime().Unix(),
			"mtime %s обязан быть SOURCE_DATE_EPOCH, а не временем раскладки", path)
		return nil
	}))
}

func TestChangelogIsDatedBySourceDateEpoch(t *testing.T) {
	dest := stage(t, "trixie", "arm64")

	reader, err := gzip.NewReader(
		strings.NewReader(string(readTree(t, dest, "/usr/share/doc/bsetup-pushd/changelog.Debian.gz"))),
	)
	require.NoError(t, err)
	body, err := io.ReadAll(reader)
	require.NoError(t, err)

	want := time.Unix(testSourceDateEpoch, 0).UTC().Format("Mon, 02 Jan 2006 15:04:05 -0700")
	assert.Containsf(t, string(body), "  "+want+"\n",
		"подпись changelog обязана нести дату SOURCE_DATE_EPOCH (%s) в формате Debian, вышло:\n%s", want, body)
	assert.Truef(t, reader.ModTime.IsZero() && reader.Name == "",
		"gzip без имени и времени (-n), иначе архив меняется с каждой сборкой: %q, %v", reader.Name, reader.ModTime)
}

// Двойная раскладка одного коммита — одинаковые деревья: те же права, mtime и
// содержимое. Отдельно от umask: у разработчика с umask 002 каталоги иначе
// получали бы 0775, и пакет зависел бы от настроек его оболочки.
func TestStagingTwiceGivesTheSameTreeWhateverTheUmask(t *testing.T) {
	first, out, err := stageWith(t, "bookworm", "arm64", fakeELF("arm64"))
	require.NoErrorf(t, err, "первая раскладка:\n%s", out)

	second := filepath.Join(t.TempDir(), "tree")
	binary := filepath.Join(t.TempDir(), "bsetup-pushd")
	require.NoError(t, os.WriteFile(binary, fakeELF("arm64"), 0o755))
	cmd := shell(t, "umask 002 && exec bash "+buildScript+" stage --dest "+second+
		" --version "+testVersion+" --dist bookworm --arch arm64 --binary "+binary)
	cmd.Env = append(os.Environ(), "SOURCE_DATE_EPOCH="+strconv.Itoa(testSourceDateEpoch))
	got, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "вторая раскладка под umask 002:\n%s", got)

	assert.Equalf(t, treeDigest(t, first), treeDigest(t, second),
		"две раскладки одного коммита обязаны совпадать — права, mtime и содержимое")
}

// Installed-Size — сумма размеров файлов в килобайтах с округлением вверх и по
// единице на каталог, как считает dpkg-gencontrol, а не `du`: занятые блоки
// зависят от файловой системы, и пакет с APFS отличался бы от пакета с ext4.
func TestInstalledSizeCountsFileSizesNotDiskBlocks(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	var want int64
	require.NoError(t, filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
		require.NoError(t, err)
		rel, _ := filepath.Rel(dest, path)
		if rel == "." {
			return nil
		}
		if rel == "DEBIAN" {
			return fs.SkipDir // служебные файлы в занятое место не входят (Policy §5.6.20)
		}
		if d.IsDir() {
			want++
			return nil
		}
		info, err := d.Info()
		require.NoError(t, err)
		want += (info.Size() + 1023) / 1024
		return nil
	}))

	assert.Equalf(t, strconv.FormatInt(want, 10), controlFields(t, dest)["Installed-Size"],
		"Installed-Size обязан считаться по размерам файлов, а не по занятым блокам")
}

// Архитектура в control задаётся флагом, а бинарь подаётся любой: без сверки
// пакет arm64 с бинарём amd64 собрался бы молча. Раскладка сверяет заголовок
// ELF и отказывает при расхождении.
func TestStagingRefusesBinaryOfAnotherArchitecture(t *testing.T) {
	for _, tc := range []struct {
		name, arch, says string
		binary           []byte
	}{
		{"amd64 в пакете arm64", "arm64", "архитектура ELF", fakeELF("amd64")},
		{"arm64 в пакете amd64", "amd64", "архитектура ELF", fakeELF("arm64")},
		{"не ELF вовсе", "amd64", "не ELF", []byte("#!/bin/sh\necho не бинарь\n")},
		{"32-битный ELF", "amd64", "ELF64", append([]byte{0x7f, 'E', 'L', 'F', 1, 1, 1}, make([]byte, 57)...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, out, err := stageWith(t, "bookworm", tc.arch, tc.binary)

			require.Errorf(t, err, "раскладка обязана отказать: %s\n%s", tc.name, out)
			assert.Containsf(t, out, tc.says, "отказ обязан назвать причину %q:\n%s", tc.says, out)
		})
	}
}

// Раскладка пишет перечень файлов для Installed-Size во временный файл и не
// читает его подстановкой процесса: код её выхода bash не проверяет даже под
// set -euo pipefail (см. deb/stage.sh). Подменный find, который отказывает на
// этом перечне, останавливает раскладку с сообщением, называющим
// Installed-Size.
func TestStagingRefusesWhenTheSizeListingFails(t *testing.T) {
	realFind, err := exec.LookPath("find")
	require.NoErrorf(t, err, "find обязан быть в системе")
	shim := t.TempDir()
	fake := "#!/usr/bin/env bash\nfor a in \"$@\"; do [ \"$a\" = -print0 ] && { echo 'find: подменный сбой' >&2; exit 1; }; done\nexec " +
		realFind + " \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(shim, "find"), []byte(fake), 0o755))

	_, out, err := stageWith(t, "bookworm", "amd64", fakeELF("amd64"),
		"PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"))

	require.Errorf(t, err, "раскладка обязана отказать, когда перечень дерева не прочитан:\n%s", out)
	assert.Containsf(t, out, "Installed-Size", "отказ обязан назвать, что не посчитано:\n%s", out)
}
