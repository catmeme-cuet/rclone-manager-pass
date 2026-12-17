// Package backup 管理一个独占前缀的归档. 调用者串行执行所有操作.
package backup

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"rclone-manager-pass/internal/snapshot"
)

const indexKey = "latest.json"
const idLayout = "20060102T150405.000000000Z"

var idPattern = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}[.][0-9]{9}Z$`)
var corrupt = errors.New("归档不完整或校验失败")

// Store.Put 必须校验回读内容后才报告成功.
type Store interface {
	List(context.Context) ([]string, error)
	Get(context.Context, string) ([]byte, error)
	Put(context.Context, string, []byte) error
	Delete(context.Context, string) error
}

type Manager struct {
	Store                 Store
	Root, Version, Secret string
	Retention             int
	last                  string
	fresh                 bool
}

type manifest struct {
	Format   int      `json:"format"`
	Current  string   `json:"current"`
	Versions []string `json:"versions"`
}
type metadata struct {
	Format   int       `json:"format"`
	ID       string    `json:"id"`
	Created  time.Time `json:"created"`
	Manager  string    `json:"manager"`
	Server   string    `json:"server"`
	Rclone   string    `json:"rclone"`
	Object   string    `json:"object"`
	Size     int       `json:"size"`
	Checksum string    `json:"sha256"`
	Digest   string    `json:"digest"`
	KeyCheck string    `json:"key_check"`
}

func ValidID(id string) bool {
	_, err := time.Parse(idLayout, id)
	return err == nil && idPattern.MatchString(id)
}
func base(id string) string    { return "backups/" + id }
func checksum(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

// 绑定凭据密钥和归档内容. 密钥必须有足够的随机性, 不随归档保存.
func (m *Manager) keyCheck(id, hash string) string {
	h := hmac.New(sha256.New, []byte(m.Secret))
	h.Write([]byte("rcm-pass-v1/" + id + "/" + hash))
	return hex.EncodeToString(h.Sum(nil))
}

// 只使用成对的版本键. 未知对象或半写入的前缀不能当作空实例.
func versions(keys []string) []string {
	files := make(map[string]bool, len(keys))
	for _, k := range keys {
		files[k] = true
	}
	var all []string
	for k := range files {
		id := strings.TrimSuffix(strings.TrimPrefix(k, "backups/"), ".json")
		if ValidID(id) && k == base(id)+".json" && files[base(id)+".tar.gz"] {
			all = append(all, id)
		}
	}
	slices.Sort(all)
	slices.Reverse(all)
	return all
}

// 网络错误或密钥错误不能触发历史任务回退. 只跳过明确损坏的版本.
func (m *Manager) load(ctx context.Context, id string) ([]byte, string, error) {
	var meta metadata
	b, err := m.Store.Get(ctx, base(id)+".json")
	if err != nil {
		return nil, "", err
	}
	if json.Unmarshal(b, &meta) != nil || meta.ID != id || meta.Object != base(id)+".tar.gz" {
		return nil, "", corrupt
	}
	if meta.Format != 1 || meta.Server != "0.3.8" {
		return nil, "", errors.New("配置格式或上游版本不兼容")
	}
	data, err := m.Store.Get(ctx, meta.Object)
	if err != nil {
		return nil, "", err
	}
	if meta.Size != len(data) || meta.Checksum != checksum(data) {
		return nil, "", corrupt
	}
	if !hmac.Equal([]byte(meta.KeyCheck), []byte(m.keyCheck(id, meta.Checksum))) {
		return nil, "", errors.New("RCLONE_MANAGER_SECRET 不匹配或密钥校验值损坏")
	}
	digest, err := snapshot.Validate(data)
	if err != nil || digest != meta.Digest {
		return nil, "", corrupt
	}
	return data, digest, nil
}

func (m *Manager) publish(ctx context.Context, ids []string) error {
	b, err := json.Marshal(manifest{1, ids[0], ids})
	if err != nil {
		return err
	}
	return m.Store.Put(ctx, indexKey, b)
}

// Restore 在上游启动前完成. 手动恢复后强制下一次提交生成新版本.
func (m *Manager) Restore(ctx context.Context, requested string) error {
	keys, err := m.Store.List(ctx)
	if err != nil {
		return err
	}
	ids := versions(keys)
	current := ""
	if requested != "" {
		if !slices.Contains(ids, requested) {
			return errors.New("指定恢复版本不存在或不完整")
		}
		ids = []string{requested}
	} else if len(keys) == 0 {
		m.fresh = true
		slog.Info("已确认 S3 前缀为空, 首次启动")
		return nil
	} else if slices.Contains(keys, indexKey) {
		b, err := m.Store.Get(ctx, indexKey)
		if err != nil {
			return err
		}
		var index manifest
		if json.Unmarshal(b, &index) == nil && index.Format == 1 && slices.Contains(ids, index.Current) {
			current = index.Current
			ids = append([]string{current}, slices.DeleteFunc(ids, func(id string) bool { return id >= current })...)
		}
	}
	for i, id := range ids {
		data, digest, err := m.load(ctx, id)
		if errors.Is(err, corrupt) && requested == "" {
			slog.Warn("跳过损坏版本", "id", id)
			continue
		}
		if err != nil {
			return err
		}
		if err := snapshot.Activate(m.Root, data); err != nil {
			return err
		}
		if requested != "" {
			slog.Warn("手动恢复, 已配置的自动任务可能重新执行, 待提交新版本", "id", id)
			m.last = ""
			return nil
		}
		if current != id {
			slog.Warn("清单缺失或归档回退, 历史自动任务可能重新执行", "id", id)
			if err := m.publish(ctx, ids[i:min(len(ids), i+m.Retention)]); err != nil {
				return err
			}
		}
		m.last = digest
		slog.Info("恢复完成", "id", id)
		return nil
	}
	return errors.New("前缀非空但找不到可恢复的完整配置")
}

// Save 先读回验证新版本, 最后移动清单指针. 失败保留上次成功摘要.
func (m *Manager) Save(ctx context.Context) (string, error) {
	digest, err := snapshot.Digest(m.Root)
	if errors.Is(err, snapshot.ErrEmpty) && m.fresh && m.last == "" {
		return "empty", nil
	}
	if err != nil {
		return "", err
	}
	if m.last == digest {
		return "unchanged", nil
	}
	data, digest, err := snapshot.Create(m.Root)
	if err != nil {
		return "", err
	}
	keys, err := m.Store.List(ctx)
	if err != nil {
		return "", err
	}
	ids := versions(keys)
	now := time.Now().UTC()
	id := now.Format(idLayout)
	if slices.Contains(keys, base(id)+".tar.gz") || slices.Contains(keys, base(id)+".json") {
		return "", errors.New("版本 ID 冲突")
	}
	meta := metadata{Format: 1, ID: id, Created: now, Manager: m.Version, Server: "0.3.8", Rclone: "1.76.0", Object: base(id) + ".tar.gz", Size: len(data), Checksum: checksum(data), Digest: digest}
	meta.KeyCheck = m.keyCheck(id, meta.Checksum)
	b, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	if err = m.Store.Put(ctx, meta.Object, data); err != nil {
		return "", err
	}
	if err = m.Store.Put(ctx, base(id)+".json", b); err != nil {
		return "", err
	}
	// 已完成读回校验, 优先提交新清单. 历史对象的可用性不应阻塞停机备份.
	keep := append([]string{id}, ids[:min(len(ids), m.Retention-1)]...)
	if err = m.publish(ctx, keep); err != nil {
		return "", err
	}
	m.last = digest
	m.fresh = false
	slog.Info("配置已提交", "id", id, "bytes", len(data))
	if len(ids) >= m.Retention {
		if err := m.prune(ctx, ids, keep); err != nil {
			slog.Warn("归档已提交, 历史清理未完成", "error", err)
		}
	}
	return id, nil
}

// 核实保留的旧版本后再删除过期版本. 不确定的读取结果只影响清理.
func (m *Manager) prune(ctx context.Context, ids, previous []string) error {
	keep := []string{previous[0]}
	var expired []string
	for _, old := range ids {
		_, _, err := m.load(ctx, old)
		if errors.Is(err, corrupt) {
			continue
		}
		if err != nil {
			return err
		}
		if len(keep) < m.Retention {
			keep = append(keep, old)
		} else {
			expired = append(expired, old)
		}
	}
	if !slices.Equal(keep, previous) {
		if err := m.publish(ctx, keep); err != nil {
			return err
		}
	}
	for _, old := range expired {
		for _, suffix := range []string{".json", ".tar.gz"} {
			if err := m.Store.Delete(ctx, base(old)+suffix); err != nil {
				slog.Warn("清理失败", "id", old, "error", err)
				break
			}
		}
	}
	return nil
}

// Inspect 提供 CLI 的只读查看和全量验证. 校验失败时保留各版本的结果.
func (m *Manager) Inspect(ctx context.Context, verify bool) (string, error) {
	keys, err := m.Store.List(ctx)
	if err != nil {
		return "", err
	}
	ids := versions(keys)
	if !verify {
		return strings.Join(ids, "\n"), nil
	}
	if len(ids) == 0 {
		return "", errors.New("没有完整归档")
	}
	var result strings.Builder
	var problem error
	for _, id := range ids {
		_, _, err := m.load(ctx, id)
		if err != nil {
			fmt.Fprintln(&result, id, err)
			problem = err
		} else {
			fmt.Fprintln(&result, id, "OK")
		}
	}
	return result.String(), problem
}
