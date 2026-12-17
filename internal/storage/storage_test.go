package storage

import (
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func configure(t *testing.T) {
	t.Helper()
	t.Setenv("S3_ENDPOINT", "https://s3.us-west-004.backblazeb2.com")
	t.Setenv("S3_REGION", "us-west-004")
	t.Setenv("S3_BUCKET", "private-backup")
	t.Setenv("S3_PREFIX", "owner/test")
	t.Setenv("S3_ACCESS_KEY_ID", "test-id")
	t.Setenv("S3_SECRET_ACCESS_KEY", "test-secret")
	t.Setenv("S3_FORCE_PATH_STYLE", "")
	t.Setenv("SSL_CERT_FILE", "")
	t.Setenv("RCLONE_CONFIG", "/business/rclone.conf")
	t.Setenv("RCLONE_DRY_RUN", "true")
	t.Setenv("RCLONE_NO_CHECK_CERTIFICATE", "true")
}

func TestNew(t *testing.T) {
	configure(t)
	s, err := New()
	if err != nil {
		t.Fatal(err)
	}
	if s.binary != "/usr/local/bin/rclone" || !slices.Contains(s.env, "RCLONE_S3_FORCE_PATH_STYLE=true") {
		t.Fatal("默认配置错误")
	}
	for _, item := range s.env {
		if !strings.HasPrefix(item, "RCLONE_S3_") && !strings.HasPrefix(item, "HOME=") {
			t.Fatal("子进程继承了其他环境变量")
		}
	}
	t.Setenv("S3_FORCE_PATH_STYLE", "false")
	s, err = New()
	if err != nil || !slices.Contains(s.env, "RCLONE_S3_FORCE_PATH_STYLE=false") {
		t.Fatal("未使用虚拟主机模式")
	}
	for name, values := range map[string][]string{
		"S3_ENDPOINT":          {"", "http://localhost", "https://", "https://a/path", "https://a:0", "https://user@a", "https://a?", "https://a#x", "https://a:65536"},
		"S3_REGION":            {"", "  ", "us/test"},
		"S3_BUCKET":            {"", "../other", "a/b"},
		"S3_PREFIX":            {"", "..", "a/../b", "a/./b", "/", "a//b", `a\b`, "%2e%2e"},
		"S3_ACCESS_KEY_ID":     {""},
		"S3_SECRET_ACCESS_KEY": {"", "test-secret\n"},
		"S3_FORCE_PATH_STYLE":  {"invalid"},
	} {
		for _, value := range values {
			t.Run(name, func(t *testing.T) {
				t.Setenv(name, value)
				if _, err := New(); err == nil || strings.Contains(err.Error(), "test-secret") {
					t.Errorf("无效配置未正确拒绝 %q", value)
				}
			})
		}
	}
}

// 仅替换本包测试实例的二进制路径，所有请求发往回环 HTTPS 服务。
func localS3(t *testing.T, handler http.HandlerFunc) *S3 {
	t.Helper()
	binary := "/usr/bin/rclone"
	if _, err := os.Stat(binary); err != nil {
		binary = "/usr/local/bin/rclone"
		if _, err := os.Stat(binary); err != nil {
			t.Skip("未安装 rclone")
		}
	}
	configure(t)
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	ca := t.TempDir() + "/ca.pem"
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("S3_ENDPOINT", srv.URL)
	t.Setenv("SSL_CERT_FILE", ca)
	s, err := New()
	if err != nil {
		t.Fatal(err)
	}
	s.binary = binary
	return s
}

func TestList(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		keys   []string
	}{
		{200, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`, []string{}},
		{200, `<ListBucketResult><Contents><Key>owner/test/backups/v.json</Key><Size>1</Size></Contents><Contents><Key>owner/test/unknown</Key><Size>0</Size></Contents></ListBucketResult>`, []string{"backups/v.json", "unknown"}},
		{404, `<Error><Code>NoSuchBucket</Code></Error>`, nil},
		{403, `<Error><Code>AccessDenied</Code></Error>`, nil},
		{500, `<Error><Code>InternalError</Code></Error>`, nil},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			s := localS3(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || strings.TrimSuffix(r.URL.Path, "/") != "/private-backup" || r.URL.Query().Get("prefix") != "owner/test/" || r.URL.Query().Get("list-type") != "2" || !strings.Contains(r.Header.Get("Authorization"), "Credential=test-id/") {
					t.Errorf("意外请求 %s %s", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			got, err := s.List(t.Context())
			slices.Sort(got)
			if (err != nil) != (tc.keys == nil) || !slices.Equal(got, tc.keys) {
				t.Fatalf("List = %v, %v", got, err)
			}
		})
	}
}

func TestObjects(t *testing.T) {
	for _, key := range []string{"latest.json", "backups/20261216T120000Z.tar.gz"} {
		t.Run(key, func(t *testing.T) { testObject(t, key) })
	}
}

func testObject(t *testing.T, key string) {
	var mu sync.Mutex
	var data []byte
	var exists bool
	s := localS3(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/private-backup/owner/test/"+key {
			t.Errorf("意外请求 %s %s", r.Method, r.URL)
			w.WriteHeader(403)
			return
		}
		switch r.Method {
		case "PUT":
			b, err := io.ReadAll(r.Body)
			if err != nil || int64(len(b)) != r.ContentLength || r.Header.Get("X-Amz-Trailer") != "" || r.Header.Get("X-Amz-Checksum-Crc32") != "" {
				t.Errorf("上传不兼容 %v", err)
			}
			if string(b) != "bad" {
				data = b
				exists = true
			}
			w.Header().Set("ETag", `"opaque"`)
		case "GET", "HEAD":
			if !exists {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
			if r.Method == "GET" {
				w.Write(data)
			}
		case "DELETE":
			exists = false
			w.WriteHeader(204)
		default:
			t.Errorf("不支持的操作 %s", r.Method)
			w.WriteHeader(405)
		}
	})
	ctx := t.Context()
	for _, v := range []string{"", "old", "new"} {
		if err := s.Put(ctx, key, []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Put(ctx, key, []byte("bad")); err == nil {
		t.Fatal("写入未生效却返回成功")
	}
	if b, err := s.Get(ctx, key); err != nil || string(b) != "new" {
		t.Fatalf("Get = %q, %v", b, err)
	}
	if err := s.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, key); err == nil {
		t.Fatal("未报告对象缺失")
	}
}

func TestLimits(t *testing.T) {
	configure(t)
	s, err := New()
	if err != nil {
		t.Fatal(err)
	}
	s.binary = "/bin/echo"
	if _, err = s.run(t.Context(), nil, 3, "long"); err == nil {
		t.Fatal("未限制输出")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = s.List(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消失败 %v", err)
	}
}
