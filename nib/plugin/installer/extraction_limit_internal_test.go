package installer

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
)

type tarLimitEntry struct {
	name string
	data []byte
}

func tarGzReaderForLimitTest(t *testing.T, entries ...tarLimitEntry) *tar.Reader {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		hdr := &tar.Header{Name: entry.name, Mode: 0o644, Size: int64(len(entry.data)), Typeflag: tar.TypeReg}
		require.NoError(t, tw.WriteHeader(hdr))
		_, err := tw.Write(entry.data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	gzReader, err := gzip.NewReader(bytes.NewReader(buf.Bytes()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = gzReader.Close() })
	return tar.NewReader(gzReader)
}

func TestExtractTarGzToDirEnforcesRemainingTotalBeforeWrite(t *testing.T) {
	t.Run("two four-byte entries fit total eight", func(t *testing.T) {
		dir := t.TempDir()
		tr := tarGzReaderForLimitTest(t,
			tarLimitEntry{name: "a", data: []byte("aaaa")},
			tarLimitEntry{name: "b", data: []byte("bbbb")},
		)
		require.NoError(t, extractTarGzToDir(dir, tr, 6, 8, 10))
		require.Equal(t, "aaaa", readPluginExtractedFile(t, filepath.Join(dir, "a")))
		require.Equal(t, "bbbb", readPluginExtractedFile(t, filepath.Join(dir, "b")))
	})
	t.Run("second five-byte entry rejected without partial file", func(t *testing.T) {
		dir := t.TempDir()
		tr := tarGzReaderForLimitTest(t,
			tarLimitEntry{name: "a", data: []byte("aaaa")},
			tarLimitEntry{name: "b", data: []byte("bbbbb")},
		)
		err := extractTarGzToDir(dir, tr, 6, 8, 10)
		require.Error(t, err)
		require.Contains(t, err.Error(), "exceeds")
		require.Equal(t, "aaaa", readPluginExtractedFile(t, filepath.Join(dir, "a")))
		_, statErr := os.Lstat(filepath.Join(dir, "b"))
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})
}

func readPluginExtractedFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

type zipLimitEntry struct {
	name string
	data []byte
}

func zipReaderForLimitTest(t *testing.T, entries ...zipLimitEntry) *zip.Reader {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, entry := range entries {
		writer, err := zw.Create(entry.name)
		require.NoError(t, err)
		_, err = writer.Write(entry.data)
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	require.NoError(t, err)
	return zr
}

func TestExtractZipToDirEnforcesRemainingTotalBeforeWrite(t *testing.T) {
	t.Run("two four-byte entries fit total eight", func(t *testing.T) {
		dir := t.TempDir()
		zr := zipReaderForLimitTest(t,
			zipLimitEntry{name: "a", data: []byte("aaaa")},
			zipLimitEntry{name: "b", data: []byte("bbbb")},
		)
		require.NoError(t, harnessinstaller.ExtractZipToDir(dir, zr, 6, 8, 10))
		require.Equal(t, "aaaa", readPluginExtractedFile(t, filepath.Join(dir, "a")))
		require.Equal(t, "bbbb", readPluginExtractedFile(t, filepath.Join(dir, "b")))
	})
	t.Run("second five-byte entry rejected without partial file", func(t *testing.T) {
		dir := t.TempDir()
		zr := zipReaderForLimitTest(t,
			zipLimitEntry{name: "a", data: []byte("aaaa")},
			zipLimitEntry{name: "b", data: []byte("bbbbb")},
		)
		err := harnessinstaller.ExtractZipToDir(dir, zr, 6, 8, 10)
		require.Error(t, err)
		require.Contains(t, err.Error(), "exceeds")
		require.Equal(t, "aaaa", readPluginExtractedFile(t, filepath.Join(dir, "a")))
		_, statErr := os.Lstat(filepath.Join(dir, "b"))
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})
}

func TestExtractArchiveEntryFileBoundedStrictWriteBound(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()

	destRel := "entry"
	seed, err := root.OpenFile(destRel, os.O_CREATE|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	require.NoError(t, seed.Close())
	alias := filepath.Join(dir, "alias")
	require.NoError(t, os.Link(filepath.Join(dir, destRel), alias))

	_, err = harnessinstaller.ExtractArchiveEntryFileBounded(root, bytes.NewReader([]byte("12345")), "overflow", destRel, 0o644, 6, 4)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds")
	info, err := os.Stat(alias)
	require.NoError(t, err)
	require.EqualValues(t, 4, info.Size(), "helper must not write beyond the remaining budget")
	_, statErr := os.Lstat(filepath.Join(dir, destRel))
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestExtractArchiveEntryFileBoundedStreamingLimit(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	_, err = harnessinstaller.ExtractArchiveEntryFileBounded(root, bytes.NewReader([]byte("12345")), "lying", "lying", 0o644, 6, 4)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds")
	_, statErr := os.Lstat(filepath.Join(dir, "lying"))
	require.ErrorIs(t, statErr, os.ErrNotExist)
}
