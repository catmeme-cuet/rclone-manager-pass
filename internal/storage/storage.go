// Package storage 通过独立的 rclone 进程访问备份专用的 S3 前缀。
package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	maxObject   = 64 << 20
	maxListing  = 8 << 20
	callTimeout = 60 * time.Second
)

// S3 的配置在 New 时固定。调用方只传已验证的清单和备份相对键。
type S3 struct {
	binary string
	root   string
	env    []string
}

var (
	label      = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	prefixPart = regexp.MustCompile(`^[\pL\pN_.-]+$`)
)

func validHost(host string) bool {
	if len(host) > 253 {
		return false
	}
	for _, part := range strings.Split(host, ".") {
		if !label.MatchString(part) {
			return false
		}
	}
	return true
}

func validEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || !strings.HasPrefix(raw, "https://") || u.User != nil ||
		strings.ContainsAny(raw, "?#%") || (u.Path != "" && u.Path != "/") || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
	}
	if strings.HasPrefix(u.Host, "[") {
		return net.ParseIP(u.Hostname()) != nil
	}
	return validHost(u.Hostname())
}

// New 只校验本地配置，不探测或创建桶。
func New() (*S3, error) {
	for _, name := range []string{"S3_ENDPOINT", "S3_REGION", "S3_BUCKET", "S3_PREFIX", "S3_ACCESS_KEY_ID", "S3_SECRET_ACCESS_KEY"} {
		v := os.Getenv(name)
		if v == "" || strings.TrimSpace(v) != v || strings.ContainsAny(v, "\r\n\t") {
			return nil, fmt.Errorf("缺少或无效的 %s", name)
		}
	}
	endpoint := os.Getenv("S3_ENDPOINT")
	if !validEndpoint(endpoint) {
		return nil, errors.New("S3_ENDPOINT 必须为 HTTPS 服务地址")
	}
	region := os.Getenv("S3_REGION")
	if !label.MatchString(region) || region == "other-v2-signature" {
		return nil, errors.New("无效的 S3_REGION")
	}
	bucket := os.Getenv("S3_BUCKET")
	if !validHost(bucket) || len(bucket) > 63 || net.ParseIP(bucket) != nil {
		return nil, errors.New("无效的 S3_BUCKET")
	}
	prefix := os.Getenv("S3_PREFIX")
	for _, part := range strings.Split(prefix, "/") {
		if part == "." || part == ".." || !prefixPart.MatchString(part) {
			return nil, errors.New("无效的 S3_PREFIX")
		}
	}
	style := os.Getenv("S3_FORCE_PATH_STYLE")
	if style == "" {
		style = "true"
	}
	if style != "true" && style != "false" {
		return nil, errors.New("S3_FORCE_PATH_STYLE 必须为 true 或 false")
	}

	// 不继承业务环境、代理、AWS 配置或其他 RCLONE_* 开关。密钥不进命令行。
	env := []string{
		"HOME=/nonexistent",
		"RCLONE_S3_PROVIDER=Other",
		"RCLONE_S3_ENDPOINT=" + strings.TrimSuffix(endpoint, "/"),
		"RCLONE_S3_REGION=" + region,
		"RCLONE_S3_ACCESS_KEY_ID=" + os.Getenv("S3_ACCESS_KEY_ID"),
		"RCLONE_S3_SECRET_ACCESS_KEY=" + os.Getenv("S3_SECRET_ACCESS_KEY"),
		"RCLONE_S3_FORCE_PATH_STYLE=" + style,
	}
	if ca := os.Getenv("SSL_CERT_FILE"); ca != "" {
		env = append(env, "SSL_CERT_FILE="+ca)
	}
	return &S3{binary: "/usr/local/bin/rclone", root: ":s3:" + bucket + "/" + prefix + "/", env: env}, nil
}

func (s *S3) run(ctx context.Context, input io.Reader, limit int, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	args = append(args, "--config", os.DevNull, "--s3-no-check-bucket", "--retries", "1", "--low-level-retries", "1")
	cmd := exec.CommandContext(ctx, s.binary, args...)
	cmd.Env, cmd.Stdin = s.env, input
	// 不转发可能含有签名 URL、凭据或服务端正文的 stderr。
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, int64(limit)+1))
	if readErr != nil || len(data) > limit {
		cancel()
		_ = cmd.Wait()
		if readErr != nil {
			return nil, readErr
		}
		return nil, fmt.Errorf("rclone %s 输出超过 %d 字节", args[0], limit)
	}
	err = cmd.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("rclone %s 失败: %w", args[0], err)
	}
	return data, nil
}

// List 递归列出所有文件，未知键也交给恢复层判断。
func (s *S3) List(ctx context.Context) ([]string, error) {
	// 直接列举带斜杠的前缀，不要求存在同名对象或目录标记，也不需要桶根权限。
	// 只有成功返回的数组才能表示空前缀，绝不吞掉目录不存在等错误。
	data, err := s.run(ctx, nil, maxListing, "lsjson", s.root, "-R", "--files-only",
		"--no-modtime", "--no-mimetype", "--s3-no-head-object", "--s3-list-version", "2",
		"--s3-directory-markers=false")
	if err != nil {
		return nil, err
	}
	var objects []struct{ Path string }
	if json.Unmarshal(data, &objects) != nil || objects == nil {
		return nil, errors.New("无效的 rclone 列表")
	}
	keys := make([]string, len(objects))
	for i, obj := range objects {
		if obj.Path == "" {
			return nil, errors.New("rclone 列表缺少对象键")
		}
		keys[i] = obj.Path
	}
	return keys, nil
}

// Get 精确读取单个键，防止 cat 把缺失的对象当成目录递归拼接。
func (s *S3) Get(ctx context.Context, key string) ([]byte, error) {
	return s.run(ctx, strings.NewReader(key+"\n"), maxObject, "cat", s.root,
		"--files-from-raw", "-", "--no-traverse", "--s3-no-head-object", "--error-on-no-transfer")
}

// Put 强制覆盖并读回逐字节核对，不依赖修改时间、文件大小或 ETag。
func (s *S3) Put(ctx context.Context, key string, b []byte) error {
	if len(b) > maxObject {
		return errors.New("对象超过上传限制")
	}
	// 已知长度的单次 PUT 避免 B2 不兼容的分块签名和追加校验头。
	_, err := s.run(ctx, bytes.NewReader(b), 0, "rcat", s.root+key, "--size", strconv.Itoa(len(b)),
		"--s3-no-head-object", "--s3-no-head", "--s3-use-unsigned-payload=true", "--s3-disable-checksum")
	if err != nil {
		return err
	}
	got, err := s.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("写入后读回失败: %w", err)
	}
	if !bytes.Equal(got, b) {
		return errors.New("写入后读回内容不一致")
	}
	return nil
}

// Delete 只删除指定对象。
func (s *S3) Delete(ctx context.Context, key string) error {
	_, err := s.run(ctx, nil, 0, "deletefile", s.root+key)
	return err
}
