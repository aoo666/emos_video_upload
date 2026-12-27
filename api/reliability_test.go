package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
		if authenticated, retryAfter, _ := auth.checkRequest(authRequest("", "", false)); authenticated || retryAfter != 0 {
			t.Fatalf("anonymous request: authenticated=%v retryAfter=%v", authenticated, retryAfter)
		}
	}
	if authenticated, _, _ := auth.checkRequest(authRequest("admin", "secret", true)); !authenticated {
		t.Fatal("correct credentials should work after anonymous probes")
	}

	for range maxLoginFailures {
		if authenticated, _, _ := auth.checkRequest(authRequest("admin", "wrong", true)); authenticated {
			t.Fatal("wrong credentials authenticated")
		}
	}
	// Even correct credentials are refused while blocked.
	authenticated, retryAfter, _ := auth.checkRequest(authRequest("admin", "secret", true))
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

func TestResolvePartSize(t *testing.T) {
	// A stored part size wins over config changes so resume stays consistent.
	size, count := resolvePartSize(50<<20, 1000<<20, 0, 0, 100<<20)
	if size != 100<<20 || count != 10 {
		t.Fatalf("cached part size: got %d/%d", size, count)
	}
	// Files needing more than 1000 parts grow the part size instead of failing.
	size, count = resolvePartSize(5<<20, 20<<30, 0, 0, 0)
	if count > maxMultipartParts || size <= 5<<20 {
		t.Fatalf("part size should grow: got %d/%d", size, count)
	}
	// Server min/max clamps still apply.
	size, _ = resolvePartSize(1<<20, 100<<20, 8<<20, 0, 0)
	if size != 8<<20 {
		t.Fatalf("min clamp: got %d", size)
	}
	size, _ = resolvePartSize(500<<20, 100<<20, 0, 64<<20, 0)
	if size != 64<<20 {
		t.Fatalf("max clamp: got %d", size)
	}
}

func TestPresignExpiryAndValidation(t *testing.T) {
	fetchedAt := time.Unix(1_700_000_000, 0)
	presigns := []MultipartPresign{
		{Number: 1, UploadURL: "https://example.com/part?X-Amz-Expires=3600"},
		{Number: 2, UploadURL: "https://example.com/part2?X-Amz-Expires=3600"},
	}
	if err := validatePresigns(presigns, 2); err != nil {
		t.Fatal(err)
	}
	expiry := presignExpiry(presigns, fetchedAt)
	if want := fetchedAt.Add(58 * time.Minute); !expiry.Equal(want) {
		t.Fatalf("expiry = %v, want %v", expiry, want)
	}
	// Without X-Amz-Expires, fall back to a conservative lifetime.
	expiry = presignExpiry([]MultipartPresign{{Number: 1, UploadURL: "https://example.com/p"}}, fetchedAt)
	if want := fetchedAt.Add(50 * time.Minute); !expiry.Equal(want) {
		t.Fatalf("fallback expiry = %v, want %v", expiry, want)
	}
	if err := validatePresigns([]MultipartPresign{{Number: 1, UploadURL: "x"}, {Number: 1, UploadURL: "y"}}, 2); err == nil {
		t.Fatal("duplicate part numbers should be rejected")
	}
	if err := validatePresigns([]MultipartPresign{{Number: 1, UploadURL: ""}}, 1); err == nil {
		t.Fatal("empty upload URL should be rejected")
	}
}

func TestMatchSavedMedia(t *testing.T) {
	medias := []VideoMedia{
		{MediaID: "other", MediaFileSize: 100, IsSelfUpload: false},
		{MediaID: "mine", MediaFileSize: 100, IsSelfUpload: true},
		{MediaID: "different-size", MediaFileSize: 200, IsSelfUpload: true},
	}
	mediaID, found := matchSavedMedia(medias, 100)
	if !found || mediaID != "mine" {
		t.Fatalf("got %q/%v", mediaID, found)
	}
	if _, found := matchSavedMedia(medias, 300); found {
		t.Fatal("size mismatch should not match")
	}
}

func TestMigrationAddsColumnsToExistingDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")

	// Simulate a database created by the previous release.
	legacy, err := OpenDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"presigns_expires_at", "part_size", "save_attempted", "media_id"} {
		if _, err := legacy.sql.ExecContext(ctx, "ALTER TABLE upload_tokens DROP COLUMN "+column); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := legacy.sql.ExecContext(ctx, `PRAGMA user_version = 0`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := OpenDatabase(path)
	if err != nil {
		t.Fatalf("opening legacy database should migrate, not fail: %v", err)
	}
	defer db.Close()
	for _, column := range []string{"presigns_expires_at", "part_size", "save_attempted", "media_id"} {
		exists, err := db.columnExists(ctx, "upload_tokens", column)
		if err != nil || !exists {
			t.Fatalf("column %s missing after migration (exists=%v err=%v)", column, exists, err)
		}
	}
	var version int
	if err := db.sql.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil || version != 1 {
		t.Fatalf("user_version = %d, err = %v", version, err)
	}
}

func TestSaveAttemptedAndCompletionRoundTrip(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	record := UploadTokenRecord{
		CacheKey: "key-1", Path: "/videos/a.mkv", FileSize: 100, FileMtimeNS: 42,
		Storage: "zn_r2_upload", TokenType: "multipart", FileID: "file-1",
		RawJSON: "{}", ExpiresAt: time.Now().Add(time.Hour),
	}
	if err := db.SaveUploadToken(ctx, record); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkSaveAttempted(ctx, "key-1"); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetUploadToken(ctx, "key-1")
	if err != nil || !got.SaveAttempted || got.Completed {
		t.Fatalf("after mark: %+v err=%v", got, err)
	}
	if err := db.CompleteUploadToken(ctx, "key-1", "media-9"); err != nil {
		t.Fatal(err)
	}
	got, err = db.GetUploadToken(ctx, "key-1")
	if err != nil || !got.Completed || got.MediaID != "media-9" {
		t.Fatalf("after complete: %+v err=%v", got, err)
	}
}

func TestHealthEndpoint(t *testing.T) {
	server := &Server{cfg: Config{Version: "v-test"}}
	recorder := httptest.NewRecorder()
	server.handleHealth(recorder, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("health status = %d", recorder.Code)
	}
	if body := recorder.Body.String(); body == "" || !containsAll(body, `"status":"ok"`, `"version":"v-test"`) {
		t.Fatalf("unexpected health body: %s", body)
	}
}

func containsAll(value string, parts ...string) bool {
	for _, part := range parts {
		if !strings.Contains(value, part) {
			return false
		}
	}
	return true
}

func TestBatchCreateValidatesBeforeCreating(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	videoPath := filepath.Join(root, "a.mkv")
	if err := os.WriteFile(videoPath, []byte("fake video"), 0o600); err != nil {
		t.Fatal(err)
	}
	ffprobe := filepath.Join(root, "ffprobe")
	script := "#!/bin/sh\ncat <<'JSON'\n{\"streams\":[{\"codec_type\":\"video\",\"codec_name\":\"hevc\",\"width\":1920,\"height\":1080}],\"format\":{\"duration\":\"60.0\"}}\nJSON\n"
	if err := os.WriteFile(ffprobe, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := &Server{
		db:  db,
		cfg: Config{VideoRoot: root, FFprobePath: ffprobe, EMOSFileStorage: []string{"zn_r2_upload"}, TaskConcurrency: 1},
	}
	server.tasks = NewTaskManager(server)
	defer server.tasks.Close()

	body := `{"tasks":[
		{"path":"` + videoPath + `","item_type":"vl","item_id":1,"file_storage":"zn_r2_upload"},
		{"path":"` + videoPath + `","item_type":"bogus","item_id":2,"file_storage":"zn_r2_upload"}
	]}`
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/upload/tasks/batch", strings.NewReader(body))
	server.handleCreateBatchTasks(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("batch status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	_, total, err := db.ListTasksPage(ctx, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 0 {
		t.Fatalf("invalid batch created %d tasks, want 0", total)
	}
}

func TestUpdateProgressThrottlesAndWritesColumns(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task := testTask("task-progress", "/videos/a.mkv")
	if _, _, err := db.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	server := &Server{db: db, cfg: Config{TaskConcurrency: 1}}
	manager := NewTaskManager(server)
	defer manager.Close()

	if err := manager.UpdateProgress(task.ID, "上传分片", 50, 50, 100); err != nil {
		t.Fatal(err)
	}
	// Same stage within a second: throttled, stored value unchanged.
	if err := manager.UpdateProgress(task.ID, "上传分片", 60, 60, 100); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetTask(ctx, task.ID)
	if err != nil || got.UploadedBytes != 50 {
		t.Fatalf("throttled progress = %d, err = %v", got.UploadedBytes, err)
	}
	// Stage change always writes.
	if err := manager.UpdateProgress(task.ID, "合并分片", 94, 100, 100); err != nil {
		t.Fatal(err)
	}
	got, err = db.GetTask(ctx, task.ID)
	if err != nil || got.Stage != "合并分片" || got.UploadedBytes != 100 {
		t.Fatalf("stage-change progress = %+v, err = %v", got, err)
	}
}

func TestSessionCookieLoginAndCSRFGuard(t *testing.T) {
	server := &Server{auth: NewAuth("admin", "secret")}
	login := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	login.SetBasicAuth("admin", "secret")
	recorder := httptest.NewRecorder()
	server.handleLogin(recorder, login)
	if recorder.Code != http.StatusOK {
		t.Fatalf("login status = %d", recorder.Code)
	}
	var session *http.Cookie
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == sessionCookie {
			session = cookie
		}
	}
	if session == nil || !session.HttpOnly {
		t.Fatalf("expected HttpOnly session cookie, got %+v", session)
	}

	authenticated, _, viaCookie := server.auth.checkRequest(cookieRequest(session))
	if !authenticated || !viaCookie {
		t.Fatal("session cookie should authenticate")
	}
	tampered := *session
	tampered.Value += "x"
	if authenticated, _, _ := server.auth.checkRequest(cookieRequest(&tampered)); authenticated {
		t.Fatal("tampered session cookie must not authenticate")
	}

	handler := server.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	blocked := httptest.NewRecorder()
	handler.ServeHTTP(blocked, cookieRequest(session))
	if blocked.Code != http.StatusForbidden {
		t.Fatalf("cookie write without header: status = %d", blocked.Code)
	}
	allowedRequest := cookieRequest(session)
	allowedRequest.Header.Set("X-Requested-With", "XMLHttpRequest")
	allowed := httptest.NewRecorder()
	handler.ServeHTTP(allowed, allowedRequest)
	if allowed.Code != http.StatusOK {
		t.Fatalf("cookie write with header: status = %d", allowed.Code)
	}
}

func cookieRequest(cookie *http.Cookie) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/api/tasks", nil)
	request.AddCookie(cookie)
	return request
}

func TestCleanupUploadTokens(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	insert := func(key string, completed, saveAttempted bool, updatedAt, expiresAt time.Time) {
		record := UploadTokenRecord{
			CacheKey: key, Path: "/videos/a.mkv", FileSize: 1, FileMtimeNS: 1,
			Storage: "zn_r2_upload", TokenType: "multipart", FileID: key,
			RawJSON: "{}", ExpiresAt: expiresAt, Completed: completed, SaveAttempted: saveAttempted,
		}
		if err := db.SaveUploadToken(ctx, record); err != nil {
			t.Fatal(err)
		}
		if _, err := db.sql.ExecContext(ctx, `UPDATE upload_tokens SET updated_at = ? WHERE cache_key = ?`,
			formatTime(updatedAt), key); err != nil {
			t.Fatal(err)
		}
	}
	insert("old-completed", true, true, now.Add(-31*24*time.Hour), now.Add(-time.Hour))
	insert("recent-completed", true, true, now.Add(-time.Hour), now.Add(-time.Hour))
	insert("old-expired", false, false, now.Add(-10*24*time.Hour), now.Add(-8*24*time.Hour))
	insert("save-attempted", false, true, now.Add(-10*24*time.Hour), now.Add(-8*24*time.Hour))
	insert("active", false, false, now, now.Add(time.Hour))

	removed, err := db.CleanupUploadTokens(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}
	for _, key := range []string{"recent-completed", "save-attempted", "active"} {
		if _, err := db.GetUploadToken(ctx, key); err != nil {
			t.Fatalf("%s should be kept: %v", key, err)
		}
	}
}

func TestSummarizeProbeSkipsAttachedPicture(t *testing.T) {
	metadata := map[string]any{
		"streams": []any{
			map[string]any{
				"codec_type": "video", "codec_name": "mjpeg",
				"width": float64(500), "height": float64(500),
				"disposition": map[string]any{"attached_pic": float64(1)},
			},
			map[string]any{
				"codec_type": "video", "codec_name": "hevc",
				"width": float64(3840), "height": float64(2160),
				"avg_frame_rate": "24000/1001", "pix_fmt": "yuv420p10le",
			},
			map[string]any{"codec_type": "audio", "codec_name": "aac"},
		},
		"format": map[string]any{"duration": "3600.0", "bit_rate": "20000000"},
	}
	summary := summarizeProbe(metadata)
	if summary.VideoStreams != 1 || summary.Width != 3840 || summary.VideoCodec != "hevc" {
		t.Fatalf("unexpected summary: %+v", summary)
	}
}
