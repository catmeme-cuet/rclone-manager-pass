// Package snapshot 在内存中创建受大小限制的配置快照, 在独立目录中验证和激活.
package snapshot

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const maxSize = 32 << 20
const maxFiles = 8192

var trees = []string{"config", "data"}

// 只接受规范化路径. 拒绝把缓存、日志及应用下载的二进制重新写入业务目录.
func allowed(name string) bool {
	if !filepath.IsLocal(name) || filepath.Clean(name) != name || strings.ContainsAny(name, "\\\x00") || len(name) > 2048 {
		return false
	}
	if !strings.HasPrefix(name, "config/") && !strings.HasPrefix(name, "data/") {
		return false
	}
	for _, p := range []string{"data/logs", "data/cache", "data/bin", "data/rclone", "data/rclone.exe", "data/instance.lock", "data/send-to"} {
		if name == p || strings.HasPrefix(name, p+"/") {
			return false
		}
	}
	return true
}

// 在根目录约束下读取, 防止并发改名把快照引到目录外. 不接受链接或设备.
func capture(root string) (map[string][]byte, error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	files := map[string][]byte{}
	left := int64(maxSize)
	for _, tree := range trees {
		err = fs.WalkDir(dir.FS(), tree, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if path != tree && !allowed(path) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if !d.Type().IsRegular() || path == tree || len(files) >= maxFiles {
				return fmt.Errorf("配置类型或数量异常: %s", path)
			}
			f, err := dir.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if err != nil {
				return err
			}
			defer f.Close()
			info, err := f.Stat()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || info.Size() > left {
				return fmt.Errorf("文件无效或超限: %s", path)
			}
			b, err := io.ReadAll(io.LimitReader(f, left+1))
			if err != nil {
				return err
			}
			left -= int64(len(b))
			if left < 0 {
				return errors.New("配置超过 32 MiB")
			}
			files[path] = b
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

func names(files map[string][]byte) []string {
	paths := make([]string, 0, len(files))
	for k := range files {
		paths = append(paths, k)
	}
	slices.Sort(paths)
	return paths
}
func digest(files map[string][]byte) string {
	h := sha256.New()
	for _, k := range names(files) {
		fmt.Fprintf(h, "%d:%s%d:", len(k), k, len(files[k]))
		h.Write(files[k])
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// ErrEmpty 表示上游尚未生成配置. 不能用空快照覆盖曾成功恢复的配置.
var ErrEmpty = errors.New("没有可备份的配置")

func Digest(root string) (string, error) {
	files, err := capture(root)
	if err != nil {
		return "", err
	}
	if len(files) == 0 {
		return "", ErrEmpty
	}
	return digest(files), nil
}

// 快照前后都要重新读取源目录, 避免将写入中的设置发布为最新版本.
func Create(root string) ([]byte, string, error) {
	before, err := Digest(root)
	if err != nil {
		return nil, "", err
	}
	files, err := capture(root)
	if err != nil {
		return nil, "", err
	}
	after, err := Digest(root)
	if err != nil {
		return nil, "", err
	}
	if before != digest(files) || before != after {
		return nil, "", errors.New("快照期间配置发生变化")
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, k := range names(files) {
		if err = tw.WriteHeader(&tar.Header{Name: k, Mode: 0600, Size: int64(len(files[k])), Typeflag: tar.TypeReg}); err != nil {
			return nil, "", err
		}
		if _, err = tw.Write(files[k]); err != nil {
			return nil, "", err
		}
	}
	if err = tw.Close(); err != nil {
		return nil, "", err
	}
	if err = gz.Close(); err != nil {
		return nil, "", err
	}
	b := buf.Bytes()
	got, err := Validate(b)
	if err != nil {
		return nil, "", err
	}
	if got != before {
		return nil, "", errors.New("快照摘要不匹配")
	}
	return b, got, nil
}

func unpack(data []byte) (map[string][]byte, error) {
	if len(data) > maxSize {
		return nil, errors.New("归档超过 32 MiB")
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	// 对 tar 头和扩展元数据的总开销也设上限.
	bounded := &io.LimitedReader{R: gz, N: maxSize + 16<<20}
	tr := tar.NewReader(bounded)
	files := map[string][]byte{}
	left := int64(maxSize)
	for {
		h, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, e
		}
		_, exists := files[h.Name]
		if exists || !allowed(h.Name) || h.Typeflag != tar.TypeReg || h.Size < 0 || h.Size > left || len(files) >= maxFiles {
			return nil, errors.New("归档含重复、越界或非法条目")
		}
		b, e := io.ReadAll(tr)
		if e != nil {
			return nil, e
		}
		left -= h.Size
		files[h.Name] = b
	}
	if n, e := io.Copy(io.Discard, bounded); e != nil || n != 0 || bounded.N == 0 {
		return nil, errors.New("归档尾部异常")
	}
	// 默认配置可延迟落盘. 有设置文件时验证内容, 不允许整个快照为空.
	if len(files) == 0 {
		return nil, errors.New("没有可备份的配置")
	}
	if b, ok := files["data/settings.json"]; ok {
		var settings map[string]json.RawMessage
		if err = json.Unmarshal(b, &settings); err != nil || settings == nil {
			return nil, errors.New("无效的 data/settings.json")
		}
	}
	return files, nil
}
func Validate(data []byte) (string, error) {
	files, err := unpack(data)
	if err != nil {
		return "", err
	}
	return digest(files), nil
}

// root 是专用可写目录, 所有新旧目录都在同一可写层中, 不移动镜像层目录.
func Activate(root string, data []byte) error {
	files, err := unpack(data)
	if err != nil {
		return err
	}
	stage, err := os.MkdirTemp(root, ".restore-")
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stage)
		}
	}()
	for _, tree := range trees {
		if err = os.Mkdir(filepath.Join(stage, tree), 0700); err != nil {
			return err
		}
	}
	for k, b := range files {
		path := filepath.Join(stage, k)
		if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		if err = os.WriteFile(path, b, 0600); err != nil {
			return err
		}
	}
	var undo []func() error
	rollback := func(cause error) error {
		for i := len(undo) - 1; i >= 0; i-- {
			if e := undo[i](); e != nil {
				cleanup = false
				cause = errors.Join(cause, fmt.Errorf("回滚失败, 保留 %s: %w", stage, e))
			}
		}
		return cause
	}
	for _, tree := range trees {
		dst := filepath.Join(root, tree)
		old := filepath.Join(stage, "old-"+tree)
		src := filepath.Join(stage, tree)
		if err = os.Rename(dst, old); err == nil {
			undo = append(undo, func() error { return os.Rename(old, dst) })
		} else if !os.IsNotExist(err) {
			return rollback(err)
		}
		if err = os.Rename(src, dst); err != nil {
			return rollback(err)
		}
		undo = append(undo, func() error { return os.Rename(dst, src) })
	}
	return nil
}
