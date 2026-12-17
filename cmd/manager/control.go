package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"rclone-manager-pass/internal/backup"
	"strings"
	"time"
)

const socket = "/run/rcm-pass/manager.sock"

func listen() (net.Listener, error) {
	if err := os.MkdirAll("/run/rcm-pass", 0700); err != nil {
		return nil, err
	}
	if err := os.Remove(socket); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return net.Listen("unix", socket)
}

func client(args []string) error {
	request := strings.Join(args, " ")
	switch request {
	case "backup", "backup list", "backup verify":
	default:
		return errors.New("usage: manager backup [list|verify]")
	}
	c, err := net.DialTimeout("unix", socket, 3*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Minute))
	if _, err = fmt.Fprintln(c, request); err != nil {
		return err
	}
	r := bufio.NewReader(c)
	status, err := r.ReadString('\n')
	if err != nil {
		return err
	}
	if _, err = io.Copy(os.Stdout, r); err != nil {
		return err
	}
	if status != "ok\n" {
		return errors.New("命令未成功")
	}
	return nil
}

// 一个事件循环串行执行 CLI 和定时备份. 退避等待时不持有网络连接.
func serve(ctx context.Context, listener net.Listener, m *backup.Manager, interval time.Duration) {
	incoming := make(chan net.Conn)
	defer listener.Close()
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			select {
			case incoming <- c:
			case <-ctx.Done():
				c.Close()
				return
			}
		}
	}()
	timer := time.NewTicker(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			err := retry(ctx, func() error {
				status, err := m.Save(ctx)
				if err == nil {
					slog.Debug("周期检查", "result", status)
				}
				return err
			})
			if err != nil && ctx.Err() == nil {
				slog.Error("本轮备份失败, 下个周期再试", "error", err)
			}
		case c := <-incoming:
			reply(ctx, c, m)
		}
	}
}

func reply(ctx context.Context, c net.Conn, m *backup.Manager) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReader(io.LimitReader(c, 64)).ReadString('\n')
	if err != nil {
		return
	}
	var result string
	switch line {
	case "backup\n":
		result, err = m.Save(ctx)
	case "backup list\n", "backup verify\n":
		result, err = m.Inspect(ctx, line == "backup verify\n")
	default:
		err = errors.New("无效命令")
	}
	_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if err != nil {
		fmt.Fprintln(c, "error")
		fmt.Fprintln(c, err)
	} else {
		fmt.Fprintln(c, "ok")
	}
	if result != "" {
		fmt.Fprintln(c, result)
	}
}
