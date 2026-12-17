package snapshot

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshot(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"data/logs", "config"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "data/logs/debug"), []byte("debug"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Digest(root); !errors.Is(err, ErrEmpty) {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config/rclone.conf"), []byte("[test]"), 0600); err != nil {
		t.Fatal(err)
	}
	archive, want, err := Create(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := Activate(root, archive); err != nil {
		t.Fatal(err)
	}
	if got, err := Digest(root); err != nil || got != want {
		t.Fatal(got, err)
	}
	if _, err := os.Stat(filepath.Join(root, "data/logs")); !os.IsNotExist(err) {
		t.Fatal("日志目录未排除")
	}
	if err := os.Symlink("../config/rclone.conf", filepath.Join(root, "data/link")); err != nil {
		t.Fatal(err)
	}
	if _, err := Digest(root); err == nil {
		t.Fatal("不应包含文件链接")
	}
	if _, err := Validate(archive[:len(archive)-1]); err == nil {
		t.Fatal("不应接受截断归档")
	}
}

func TestRejectInvalidEntries(t *testing.T) {
	for _, name := range []string{"../../invalid", "data/../config/other", "/data/file", "data/logs/log", "data/settings.json"} {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := Validate(buf.Bytes()); err == nil {
			t.Errorf("应拒绝 %q", name)
		}
	}
}
