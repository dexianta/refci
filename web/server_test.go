package web

import (
	"bufio"
	"context"
	"dexianta/refci/core"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupTestRoot(t *testing.T) (string, *core.SQLiteRepo, *core.SQLiteRepo) {
	t.Helper()
	root := t.TempDir()
	if err := core.InitRoot(root); err != nil {
		t.Fatal(err)
	}
	rwDB, err := core.OpenDB(filepath.Join(root, "refci.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rwDB.Close() })
	rwRepo, err := core.NewSQLiteRepo(rwDB)
	if err != nil {
		t.Fatal(err)
	}

	roDB, err := core.OpenReadOnlyDB(filepath.Join(root, "refci.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = roDB.Close() })
	roRepo := core.NewReadOnlySQLiteRepo(roDB)

	return root, rwRepo, roRepo
}

func TestWebIndexInfoReposAndJobsFiltering(t *testing.T) {
	root, rwRepo, roRepo := setupTestRoot(t)

	if err := os.MkdirAll(filepath.Join(root, "repos", "acme--api"), 0o755); err != nil {
		t.Fatal(err)
	}
	logDir := filepath.Join(root, "logs", "acme--api")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "build-main-12345678-run1.log")
	if err := os.WriteFile(logPath, []byte("hello from build\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := rwRepo.CreateJob("run-1", "acme/api", "build", "main", "1234567890abcdef", "Dex"); err != nil {
		t.Fatal(err)
	}
	if err := rwRepo.UpdateJob("run-1", core.StatusFinished, "", logPath); err != nil {
		t.Fatal(err)
	}
	if err := rwRepo.CreateJob("run-2", "acme/web", "deploy", "dev", "fedcba9876543210", "Moiz"); err != nil {
		t.Fatal(err)
	}
	if err := rwRepo.UpdateJob("run-2", core.StatusFailed, "exit status 1", ""); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(Config{
		RootDir: root,
		DbRepo:  roRepo,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Root HTML UI
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "refci") {
		t.Fatalf("unexpected index response: status=%d", resp.StatusCode)
	}

	// Info endpoint reflects Cloudflare Access header and read-only mode
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/info", nil)
	req.Header.Set("Cf-Access-Authenticated-User-Email", "dexian@fdry.dev")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		Version    string `json:"version"`
		CanControl bool   `json:"can_control"`
		User       string `json:"user"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if info.Version != core.Version || info.CanControl || info.User != "dexian@fdry.dev" {
		t.Fatalf("unexpected info: %+v", info)
	}

	// Repos combines local mirrors and DB repos
	resp, err = http.Get(ts.URL + "/api/repos")
	if err != nil {
		t.Fatal(err)
	}
	var reposResp struct {
		Repos []string `json:"repos"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reposResp); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(reposResp.Repos) != 2 || reposResp.Repos[0] != "acme/api" || reposResp.Repos[1] != "acme/web" {
		t.Fatalf("unexpected repos: %+v", reposResp.Repos)
	}

	// Jobs filter + search
	resp, err = http.Get(ts.URL + "/api/jobs?q=moiz")
	if err != nil {
		t.Fatal(err)
	}
	var jobsResp struct {
		Jobs []jobDTO `json:"jobs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&jobsResp); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(jobsResp.Jobs) != 1 || jobsResp.Jobs[0].RunID != "run-2" || jobsResp.Jobs[0].Status != core.StatusFailed {
		t.Fatalf("unexpected search jobs: %+v", jobsResp.Jobs)
	}

	// Snapshot log read
	resp, err = http.Get(ts.URL + "/api/jobs/run-1/log")
	if err != nil {
		t.Fatal(err)
	}
	logBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(logBytes) != "hello from build\n" {
		t.Fatalf("unexpected log response: status=%d body=%q", resp.StatusCode, string(logBytes))
	}

	// Read-only mode rejects restart/cancel with 501
	resp, err = http.Post(ts.URL+"/api/jobs/run-1/restart", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("restart status=%d, want 501", resp.StatusCode)
	}
}

func TestWebLogPathEscapeRejected(t *testing.T) {
	root, rwRepo, roRepo := setupTestRoot(t)
	secretPath := filepath.Join(root, "secret.env")
	if err := os.WriteFile(secretPath, []byte("SECRET=123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rwRepo.CreateJob("run-escape", "acme/api", "build", "main", "11111111", "Dex"); err != nil {
		t.Fatal(err)
	}
	if err := rwRepo.UpdateJob("run-escape", core.StatusFinished, "", secretPath); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(Config{RootDir: root, DbRepo: roRepo})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/jobs/run-escape/log")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || strings.Contains(string(body), "SECRET") {
		t.Fatalf("escaped path was not blocked: status=%d body=%q", resp.StatusCode, string(body))
	}
}

func TestWebJobLogSSEStreamsLiveUntilDone(t *testing.T) {
	root, rwRepo, roRepo := setupTestRoot(t)
	logDir := filepath.Join(root, "logs", "acme--api")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "live.log")
	if err := os.WriteFile(logPath, []byte("line 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := rwRepo.CreateJob("run-live", "acme/api", "build", "main", "abcdef12", "Dex"); err != nil {
		t.Fatal(err)
	}
	if err := rwRepo.UpdateJob("run-live", core.StatusRunning, "", logPath); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(Config{
		RootDir:      root,
		DbRepo:       roRepo,
		PollInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/jobs/run-live/log/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	go func() {
		time.Sleep(60 * time.Millisecond)
		f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
		if err == nil {
			_, _ = f.WriteString("line 2\n")
			_ = f.Close()
		}
		time.Sleep(60 * time.Millisecond)
		_ = rwRepo.UpdateJob("run-live", core.StatusFinished, "", logPath)
	}()

	var combined strings.Builder
	var sawDone bool
	scanner := bufio.NewScanner(resp.Body)
	var eventName string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event: ") {
			eventName = strings.TrimPrefix(line, "event: ")
			continue
		}
		if strings.HasPrefix(line, "data: ") {
			payload := strings.TrimPrefix(line, "data: ")
			switch eventName {
			case "chunk":
				var c struct {
					Data string `json:"data"`
				}
				if err := json.Unmarshal([]byte(payload), &c); err == nil {
					combined.WriteString(c.Data)
				}
			case "done":
				sawDone = true
			}
		}
	}
	if !sawDone {
		t.Fatal("SSE stream did not emit done event on completion")
	}
	if got := combined.String(); got != "line 1\nline 2\n" {
		t.Fatalf("streamed log = %q, want %q", got, "line 1\nline 2\n")
	}
}

func TestWebRestartAndCancelCallbacks(t *testing.T) {
	root, rwRepo, roRepo := setupTestRoot(t)
	_ = rwRepo.CreateJob("run-done", "acme/api", "build", "main", "11111111", "Dex")
	_ = rwRepo.UpdateJob("run-done", core.StatusFinished, "", "")
	_ = rwRepo.CreateJob("run-active", "acme/api", "build", "main", "22222222", "Dex")
	_ = rwRepo.UpdateJob("run-active", core.StatusRunning, "", "")

	var restarted, canceled string
	srv, err := NewServer(Config{
		RootDir: root,
		DbRepo:  roRepo,
		OnRestart: func(j core.Job) error {
			restarted = j.RunID
			return nil
		},
		OnCancel: func(j core.Job) error {
			canceled = j.RunID
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Valid restart
	resp, err := http.Post(ts.URL+"/api/jobs/run-done/restart", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || restarted != "run-done" {
		t.Fatalf("restart failed: status=%d restarted=%q", resp.StatusCode, restarted)
	}

	// Invalid restart of running job -> 409
	resp, err = http.Post(ts.URL+"/api/jobs/run-active/restart", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for active restart, got %d", resp.StatusCode)
	}

	// Valid cancel
	resp, err = http.Post(ts.URL+"/api/jobs/run-active/cancel", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || canceled != "run-active" {
		t.Fatalf("cancel failed: status=%d canceled=%q", resp.StatusCode, canceled)
	}
}
