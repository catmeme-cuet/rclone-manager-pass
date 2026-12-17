package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestConfig(t *testing.T) {
	for _, key := range []string{"PORT", "RCLONE_MANAGER_USER", "RCLONE_MANAGER_PASS", "TZ", "RESTORE_VERSION", "BACKUP_INTERVAL", "BACKUP_RETENTION"} {
		t.Setenv(key, "")
	}
	t.Setenv("RCLONE_MANAGER_SECRET", "fixture")
	t.Setenv("S3_SECRET_ACCESS_KEY", "not-for-ui")
	c, err := parseConfig()
	if err != nil || c.interval != 3*time.Hour || c.retention != 3 {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(c.serverEnv(), " "), "not-for-ui") {
		t.Fatal("备份参数传给了业务进程")
	}
	for k, v := range map[string]string{"PORT": "65536", "RCLONE_MANAGER_USER": "admin", "RCLONE_MANAGER_PASS": "pass", "RCLONE_MANAGER_SECRET": "", "BACKUP_INTERVAL": "0s", "BACKUP_RETENTION": "0", "RESTORE_VERSION": "../bad"} {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, v)
			if _, err := parseConfig(); err == nil {
				t.Fatal("应拒绝无效配置")
			}
		})
	}
}

func TestRetrySchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		tries := 0
		failed := errors.New("offline")
		want := []int{0, 5, 20, 65, 200, 605}
		err := retry(t.Context(), func() error {
			if elapsed := time.Since(start); elapsed != time.Duration(want[tries])*time.Second {
				t.Fatalf("%d: %v", tries, elapsed)
			}
			tries++
			return failed
		})
		if !errors.Is(err, failed) || tries != 6 {
			t.Fatal(tries, err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err = retry(ctx, func() error { cancel(); return failed })
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
}
