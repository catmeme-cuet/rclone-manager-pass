package backup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type memory struct {
	files   map[string][]byte
	fail    string
	uploads int
}

func (s *memory) List(context.Context) ([]string, error) {
	var keys []string
	for k := range s.files {
		keys = append(keys, k)
	}
	return keys, nil
}
func (s *memory) Get(_ context.Context, k string) ([]byte, error) {
	if s.fail == "get:"+k {
		return nil, errors.New("offline")
	}
	return s.files[k], nil
}
func (s *memory) Put(_ context.Context, k string, b []byte) error {
	if s.fail == "put:"+k {
		return errors.New("offline")
	}
	s.files[k] = b
	s.uploads++
	return nil
}
func (s *memory) Delete(_ context.Context, k string) error { delete(s.files, k); return nil }
func storeFixture(t *testing.T) (*Manager, *memory) {
	s := &memory{files: map[string][]byte{}}
	m := &Manager{Store: s, Root: t.TempDir(), Secret: "fixture", Retention: 3}
	for _, d := range []string{"config", "data"} {
		if err := os.Mkdir(filepath.Join(m.Root, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(m.Root, "data/settings.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	return m, s
}
func save(t *testing.T, m *Manager, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(m.Root, "config/rclone.conf"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	id, err := m.Save(t.Context())
	if err != nil || !ValidID(id) {
		t.Fatal(id, err)
	}
	return id
}
func TestRotationAndRecovery(t *testing.T) {
	ctx := t.Context()
	m, s := storeFixture(t)
	if err := m.Restore(ctx, ""); err != nil {
		t.Fatal(err)
	}
	save(t, m, "first")
	second := save(t, m, "second")
	third := save(t, m, "third")
	fourth := save(t, m, "fourth")
	if len(s.files) != 7 {
		t.Fatal(len(s.files))
	}
	n := s.uploads
	if _, err := m.Save(ctx); err != nil || s.uploads != n {
		t.Fatal("重复上传", err)
	}
	delete(s.files, indexKey)
	m.Root = t.TempDir()
	if err := m.Restore(ctx, ""); err != nil {
		t.Fatal(err)
	}
	var idx manifest
	if json.Unmarshal(s.files[indexKey], &idx) != nil || idx.Current != fourth {
		t.Fatal(idx)
	}
	s.fail = "get:" + base(fourth) + ".tar.gz"
	if m.Restore(ctx, "") == nil {
		t.Fatal("网络异常不允许静默回退")
	}
	s.fail = ""
	s.files[base(fourth)+".tar.gz"] = []byte("invalid")
	if m.Restore(ctx, fourth) == nil {
		t.Fatal("指定版本损坏")
	}
	if err := m.Restore(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(s.files[indexKey], &idx) != nil || idx.Current != third {
		t.Fatal(idx)
	}
	b, err := os.ReadFile(filepath.Join(m.Root, "config/rclone.conf"))
	if err != nil || string(b) != "third" {
		t.Fatal(err)
	}
	if err = m.Restore(ctx, second); err != nil {
		t.Fatal(err)
	}
	if m.last != "" {
		t.Fatal("手动恢复必须触发再次提交")
	}
	m.Secret = "wrong"
	if m.Restore(ctx, "") == nil {
		t.Fatal("密钥错误仍继续恢复")
	}
}
func TestIncompleteCommit(t *testing.T) {
	m, s := storeFixture(t)
	ctx := t.Context()
	s.files["other"] = nil
	if m.Restore(ctx, "") == nil {
		t.Fatal("非空前缀被当作新实例")
	}
	delete(s.files, "other")
	first := save(t, m, "first")
	prev := m.last
	s.fail = "put:" + indexKey
	if err := os.WriteFile(filepath.Join(m.Root, "data/settings.json"), []byte("{\"changed\":true}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Save(ctx); err == nil || m.last != prev {
		t.Fatal("失败提交未保留成功摘要")
	}
	var idx manifest
	if json.Unmarshal(s.files[indexKey], &idx) != nil || idx.Current != first {
		t.Fatal(idx)
	}
	s.fail = ""
	if _, err := m.Save(ctx); err != nil || m.last == prev {
		t.Fatal("未重试提交", err)
	}
}
