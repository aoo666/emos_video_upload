package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIsLoopbackHost(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1":   true,
		"127.0.0.53":  true,
		"::1":         true,
		"localhost":   true,
		"LOCALHOST":   true,
		"0.0.0.0":     false,
		"::":          false,
		"192.168.1.2": false,
		"example.com": false,
		"":            false,
	} {
		if got := isLoopbackHost(host); got != want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func validServerConfig(t *testing.T) Config {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Config{
		VideoRoot:            t.TempDir(),
		FFprobePath:          executable,
		EMOSURL:              "https://emos.best",
		EMOSToken:            "token",
		EMOSFileStorage:      []string{"google_drive"},
		ServerHost:           "0.0.0.0",
		ServerPort:           8004,
		HTTPTimeout:          time.Second,
		UploadTimeout:        time.Minute,
		UploadChunkSizeBytes: minUploadChunkSize,
		UploadConcurrency:    1,
		UploadRetryMax:       1,
		TaskConcurrency:      1,
	}
}

func TestValidateServerRequiresAuthForNonLoopback(t *testing.T) {
	cfg := validServerConfig(t)
	if err := cfg.ValidateServer(); err == nil {
		t.Fatal("expected error when binding 0.0.0.0 without credentials")
	}

	cfg.ServerHost = "127.0.0.1"
	if err := cfg.ValidateServer(); err != nil {
		t.Fatalf("loopback without credentials should be allowed: %v", err)
	}

	cfg.ServerHost = "0.0.0.0"
	cfg.Username = "admin"
	cfg.Password = "secret"
	if err := cfg.ValidateServer(); err != nil {
		t.Fatalf("non-loopback with credentials should be allowed: %v", err)
	}
}

func authRequest(username, password string, withCredentials bool) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	request.RemoteAddr = "203.0.113.7:12345"
	if withCredentials {
		request.SetBasicAuth(username, password)
	}
	return request
}

func TestLoginRateLimit(t *testing.T) {
	auth := NewAuth("admin", "secret")

	// Anonymous probes must not count as failures.
	for range maxLoginFailures + 5 {
		if authenticated, retryAfter := auth.checkRequest(authRequest("", "", false)); authenticated || retryAfter != 0 {
			t.Fatalf("anonymous request: authenticated=%v retryAfter=%v", authenticated, retryAfter)
		}
	}
	if authenticated, _ := auth.checkRequest(authRequest("admin", "secret", true)); !authenticated {
		t.Fatal("correct credentials should work after anonymous probes")
	}

	for range maxLoginFailures {
		if authenticated, _ := auth.checkRequest(authRequest("admin", "wrong", true)); authenticated {
			t.Fatal("wrong credentials authenticated")
		}
	}
	// Even correct credentials are refused while blocked.
	authenticated, retryAfter := auth.checkRequest(authRequest("admin", "secret", true))
	if authenticated || retryAfter <= 0 {
		t.Fatalf("expected block after %d failures, authenticated=%v retryAfter=%v", maxLoginFailures, authenticated, retryAfter)
	}
}

func TestUploadTimeoutConfig(t *testing.T) {
	t.Chdir(t.TempDir())

	t.Setenv("UPLOAD_TIMEOUT", "3m")
	t.Setenv("R2_UPLOAD_TIMEOUT", "9m")
	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.UploadTimeout != 3*time.Minute {
		t.Fatalf("UPLOAD_TIMEOUT should win, got %v", cfg.UploadTimeout)
	}

	t.Setenv("UPLOAD_TIMEOUT", "")
	cfg, err = LoadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.UploadTimeout != 9*time.Minute {
		t.Fatalf("legacy R2_UPLOAD_TIMEOUT should apply, got %v", cfg.UploadTimeout)
	}
}

func testTask(id, path string) TaskRecord {
	now := time.Now().UTC()
	return TaskRecord{
		ID: id, Kind: "video", Path: path, FileName: filepath.Base(path),
		FileSize: 100, FileMtimeNS: 42, ItemType: "vl", ItemID: 1,
		Storage: "zn_r2_upload", Status: "queued", Stage: "等待处理",
		TotalBytes: 100, CreatedAt: now, UpdatedAt: now,
	}
}

func TestDeleteTaskKeepsOtherUploadTokens(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	first := testTask("task-1", "/videos/a.mkv")
	second := testTask("task-2", "/videos/b.mkv")
	second.Status = "error"
	for _, task := range []TaskRecord{first, second} {
		if _, _, err := db.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		err := db.SaveUploadToken(ctx, UploadTokenRecord{
			CacheKey: "key-" + task.ID, Path: task.Path, FileSize: task.FileSize,
			FileMtimeNS: task.FileMtimeNS, Storage: task.Storage,
			TokenType: "multipart", FileID: "file-" + task.ID, RawJSON: "{}",
			ExpiresAt: time.Now().Add(time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	if err := db.DeleteTask(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetUploadToken(ctx, "key-"+first.ID); err == nil {
		t.Fatal("deleted task's token should be cleaned up")
	}
	if _, err := db.GetUploadToken(ctx, "key-"+second.ID); err != nil {
		t.Fatalf("other task's token must survive for resume: %v", err)
	}
}

func waitTaskStatus(t *testing.T, db *Database, id, status string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		task, err := db.GetTask(context.Background(), id)
		if err == nil && task.Status == status {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	task, _ := db.GetTask(context.Background(), id)
	t.Fatalf("task %s stuck in status %q, want %q", id, task.Status, status)
}

func TestRetryAfterFailureDoesNotStickQueued(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	server := &Server{db: db, cfg: Config{TaskConcurrency: 1}}
	manager := NewTaskManager(server)
	defer manager.Close()

	task := testTask("task-retry", "/videos/a.mkv")
	task.Kind = "unsupported" // fails immediately, exercising the retry path
	if _, _, err := db.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(task.ID); err != nil {
		t.Fatal(err)
	}
	waitTaskStatus(t, db, task.ID, "error")

	for range 30 {
		if _, err := manager.Retry(ctx, task.ID); err != nil {
			t.Fatalf("retry failed: %v", err)
		}
		waitTaskStatus(t, db, task.ID, "error")
	}
}

func TestStartMarksFinishingRunForRestart(t *testing.T) {
	server := &Server{cfg: Config{TaskConcurrency: 1}}
	manager := NewTaskManager(server)
	defer manager.Close()

	active := &activeTask{done: make(chan struct{})}
	manager.active["task-1"] = active
	if err := manager.Start("task-1"); err != nil {
		t.Fatal(err)
	}
	if !active.restart {
		t.Fatal("Start during an active run should mark it for restart")
	}
}
