// Manager 是容器 PID 1. 只通过本机 Unix socket 接受备份请求.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"rclone-manager-pass/internal/backup"
	"rclone-manager-pass/internal/storage"
	"strconv"
	"syscall"
	"time"
)

const root = "/srv/rcm"

var version = "dev"

type config struct {
	port, tz, secret, user, password, restore string
	retention                                 int
	interval                                  time.Duration
}

func setting(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}

// 本地参数错误提前报告, 不把错误配置当作临时存储故障.
func parseConfig() (config, error) {
	c := config{port: setting("PORT", "8080"), tz: setting("TZ", "Asia/Shanghai"), secret: os.Getenv("RCLONE_MANAGER_SECRET"), user: os.Getenv("RCLONE_MANAGER_USER"), password: os.Getenv("RCLONE_MANAGER_PASS"), restore: os.Getenv("RESTORE_VERSION")}
	if c.secret == "" {
		return c, errors.New("缺少 RCLONE_MANAGER_SECRET")
	}
	if (c.user == "") != (c.password == "") {
		return c, errors.New("Web 账号和密码需同时设置或同时留空")
	}
	if c.restore != "" && !backup.ValidID(c.restore) {
		return c, errors.New("RESTORE_VERSION 必须使用完整版本 ID")
	}
	if p, e := strconv.ParseUint(c.port, 10, 16); e != nil || p == 0 {
		return c, errors.New("PORT 无效")
	}
	if _, e := time.LoadLocation(c.tz); e != nil {
		return c, errors.New("TZ 无效")
	}
	n, e := strconv.Atoi(setting("BACKUP_RETENTION", "3"))
	if e != nil || n < 1 {
		return c, errors.New("BACKUP_RETENTION 必须是正整数")
	}
	c.retention = n
	d, e := time.ParseDuration(setting("BACKUP_INTERVAL", "3h"))
	if e != nil || d <= 0 {
		return c, errors.New("BACKUP_INTERVAL 必须是正时间间隔")
	}
	c.interval = d
	return c, nil
}

// 业务进程仅继承明确列出的配置. 备份专用的 S3 参数不会进入其环境.
func (c config) serverEnv() []string {
	const home = "/home/rclone-manager"
	env := []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + home, "TZ=" + c.tz, "LANG=C.UTF-8",
		"XDG_CONFIG_HOME=" + home + "/.config", "XDG_DATA_HOME=" + home + "/.local/share", "XDG_CACHE_HOME=" + root + "/data/cache",
		"RCLONE_MANAGER_DATA_DIR=" + root + "/data", "RCLONE_MANAGER_CACHE_DIR=" + root + "/data/cache", "RCLONE_MANAGER_LOG_DIR=" + root + "/data/logs",
		"RCLONE_CONFIG=" + root + "/config/rclone.conf", "RCLONE_MANAGER_INSTALLATION_TYPE=docker", "RCLONE_MANAGER_HOST=0.0.0.0", "RCLONE_MANAGER_PORT=" + c.port, "RCLONE_MANAGER_SECRET=" + c.secret,
		"RCLONE_TRANSFERS=8", "RCLONE_CHECKERS=16", "RCLONE_BUFFER_SIZE=8M", "RCLONE_MAX_BUFFER_MEMORY=256M"}
	if c.user != "" {
		env = append(env, "RCLONE_MANAGER_USER="+c.user, "RCLONE_MANAGER_PASS="+c.password)
	}
	for _, key := range []string{"SSL_CERT_FILE", "RCLONE_MANAGER_VAULT_PASSWORD"} {
		if v := os.Getenv(key); v != "" {
			env = append(env, key+"="+v)
		}
	}
	return env
}

// 先激活再分配所有权, 应用不能替换顶层目录或控制 socket.
func prepare() error {
	for _, name := range []string{"config", "data"} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(path, 0700); err != nil {
			return err
		}
		if err := filepath.WalkDir(path, func(p string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.Type()&fs.ModeSymlink != 0 {
				return errors.New("配置存在符号链接")
			}
			return os.Lchown(p, 1000, 1000)
		}); err != nil {
			return err
		}
	}
	return nil
}

// 固定等待序列, 每轮最多六次尝试. 等待期间立即响应停机.
func retry(ctx context.Context, action func() error) error {
	delays := []int{5, 15, 45, 135, 405}
	for i := 0; ; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := action()
		if err == nil || i == len(delays) {
			return err
		}
		slog.Warn("操作失败, 等待重试", "error", err, "delay_seconds", delays[i])
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(delays[i]) * time.Second):
		}
	}
}

func run(ctx context.Context) error {
	c, err := parseConfig()
	if err != nil {
		return err
	}
	store, err := storage.New()
	if err != nil {
		return err
	}
	if c.user == "" {
		slog.Warn("未配置 Web 认证, 请用平台访问控制保护管理页面")
	}
	slog.Info("启动", "manager", version, "server", "0.3.8", "rclone", "1.76.0")
	if err = os.MkdirAll(root, 0755); err != nil {
		return err
	}
	if err = os.Chmod(root, 0755); err != nil {
		return err
	}
	m := &backup.Manager{Root: root, Store: store, Version: version, Secret: c.secret, Retention: c.retention}
	if err = retry(ctx, func() error { return m.Restore(ctx, c.restore) }); err != nil {
		return fmt.Errorf("恢复失败: %w", err)
	}
	if err = prepare(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	ctl, err := listen()
	if err != nil {
		return err
	}
	defer ctl.Close()
	server := exec.Command("/usr/local/bin/rclone-manager-server")
	server.Env = c.serverEnv()
	server.Stdout = os.Stdout
	server.Stderr = os.Stderr
	server.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: &syscall.Credential{Uid: 1000, Gid: 1000, Groups: []uint32{1000}}}
	if err = server.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- server.Wait() }()
	active, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan struct{})
	go func() { defer close(done); serve(active, ctl, m, c.interval) }()
	select {
	case err := <-exited:
		stop()
		<-done
		return fmt.Errorf("业务进程提前结束 (%v)", err)
	case <-ctx.Done():
	}
	// 业务有自己的清理顺序. 先通知 Server, 仅在超时后终止整个进程组.
	deadline, cancel := context.WithTimeout(context.Background(), 58*time.Second)
	defer cancel()
	stop()
	_ = ctl.Close()
	_ = server.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-exited:
		if err != nil {
			slog.Warn("业务退出", "error", err)
		}
	case <-time.After(30 * time.Second):
		_ = syscall.Kill(-server.Process.Pid, syscall.SIGKILL)
		return errors.New("停止上游超时, 跳过最终备份")
	}
	select {
	case <-done:
	case <-deadline.Done():
		return deadline.Err()
	}
	// 在途上传已取消, 不再有其他写入者. 停机同步不执行长退避.
	saved := make(chan error, 1)
	go func() { _, err := m.Save(deadline); saved <- err }()
	select {
	case err := <-saved:
		return err
	case <-deadline.Done():
		return deadline.Err()
	}
}

func main() {
	if len(os.Args) > 1 {
		if err := client(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(setting("LOG_LEVEL", "info"))); err != nil {
		slog.Error("LOG_LEVEL 无效")
		os.Exit(1)
	}
	slog.SetLogLoggerLevel(level)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if err := run(ctx); err != nil {
		slog.Error("Manager 退出", "error", err)
		os.Exit(1)
	}
}
