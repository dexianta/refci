package web

import (
	"context"
	"dexianta/refci/core"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed assets/index.html
var assetsFS embed.FS

const (
	DefaultAddr         = "127.0.0.1:8787"
	defaultJobsLimit    = 150
	maxJobsLimit        = 500
	defaultPollInterval = 300 * time.Millisecond
	defaultKeepalive    = 15 * time.Second
	streamChunkSize     = 64 * 1024
)

// Config configures the embedded RefCI web server.
type Config struct {
	Addr              string
	RootDir           string
	DbRepo            core.DbRepo
	Auth              AuthConfig
	OnRestart         func(core.Job) error
	OnCancel          func(core.Job) error
	PollInterval      time.Duration
	KeepaliveInterval time.Duration
}

// Server serves the RefCI web UI and JSON/SSE API.
type Server struct {
	cfg  Config
	auth *authManager
	mux  *http.ServeMux
}

// NewServer creates a Server with all routes registered.
func NewServer(cfg Config) (*Server, error) {
	if strings.TrimSpace(cfg.Addr) == "" {
		cfg.Addr = DefaultAddr
	}
	if strings.TrimSpace(cfg.RootDir) == "" {
		cfg.RootDir = core.Root
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.KeepaliveInterval <= 0 {
		cfg.KeepaliveInterval = defaultKeepalive
	}

	authMgr, err := newAuthManager(cfg.Auth, cfg.RootDir)
	if err != nil {
		return nil, err
	}

	s := &Server{
		cfg:  cfg,
		auth: authMgr,
		mux:  http.NewServeMux(),
	}
	s.routes()
	return s, nil
}

// Handler returns the root http.Handler.
func (s *Server) Handler() http.Handler {
	return s.mux
}

// ListenAndServe starts serving HTTP until ctx is canceled.
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", s.cfg.Addr, err)
	}
	return s.Serve(ctx, ln)
}

// Serve serves HTTP on an existing listener until ctx is canceled.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// WriteTimeout is intentionally 0 so SSE log streams stay open.
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		return <-errCh
	case err := <-errCh:
		return err
	}
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /{$}", s.handleIndex)
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /api/auth/config", s.handleAuthConfig)
	s.mux.HandleFunc("POST /api/auth/google/nonce", s.handleGoogleNonce)
	s.mux.HandleFunc("POST /api/auth/google", s.handleGoogleLogin)
	s.mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	s.mux.HandleFunc("GET /api/info", s.requireAuth(s.handleInfo))
	s.mux.HandleFunc("GET /api/repos", s.requireAuth(s.handleRepos))
	s.mux.HandleFunc("GET /api/jobs", s.requireAuth(s.handleListJobs))
	s.mux.HandleFunc("GET /api/jobs/{run_id}", s.requireAuth(s.handleGetJob))
	s.mux.HandleFunc("GET /api/jobs/{run_id}/log", s.requireAuth(s.handleJobLog))
	s.mux.HandleFunc("GET /api/jobs/{run_id}/log/stream", s.requireAuth(s.handleJobLogStream))
	s.mux.HandleFunc("POST /api/jobs/{run_id}/restart", s.requireAuth(s.handleRestartJob))
	s.mux.HandleFunc("POST /api/jobs/{run_id}/cancel", s.requireAuth(s.handleCancelJob))
	s.mux.HandleFunc("GET /api/ci-log", s.requireAuth(s.handleCILog))
	s.mux.HandleFunc("GET /api/ci-log/stream", s.requireAuth(s.handleCILogStream))
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.auth != nil {
			if _, ok := s.auth.sessionEmail(r); !ok {
				writeJSONError(w, http.StatusUnauthorized, "authentication required")
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) handleAuthConfig(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"auth_required": false,
			"version":       core.Version,
			"user":          strings.TrimSpace(r.Header.Get("Cf-Access-Authenticated-User-Email")),
		})
		return
	}
	user, _ := s.auth.sessionEmail(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"auth_required":    true,
		"version":          core.Version,
		"google_client_id": s.auth.clientID,
		"allowed_domains":  s.auth.allowedDomains,
		"user":             user,
	})
}

func (s *Server) handleGoogleNonce(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeJSONError(w, http.StatusNotFound, "google auth is not enabled")
		return
	}
	nonce, err := s.auth.issueNonce()
	if err != nil {
		writeJSONError(w, http.StatusTooManyRequests, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"nonce": nonce})
}

func (s *Server) handleGoogleLogin(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeJSONError(w, http.StatusNotFound, "google auth is not enabled")
		return
	}
	var body struct {
		Credential string `json:"credential"`
		Token      string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	raw := strings.TrimSpace(body.Credential)
	if raw == "" {
		raw = strings.TrimSpace(body.Token)
	}
	if raw == "" {
		writeJSONError(w, http.StatusBadRequest, "credential is required")
		return
	}

	claims, err := s.auth.verifyGoogleCredential(r.Context(), raw)
	if err != nil {
		if errors.Is(err, errEmailNotAllowed) {
			writeJSONError(w, http.StatusForbidden, "your Google account is not authorized for this workspace")
			return
		}
		writeJSONError(w, http.StatusUnauthorized, err.Error())
		return
	}
	if err := s.auth.setSessionCookie(w, r, claims.Email); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"user": claims.Email,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if s.auth != nil {
		s.auth.clearSessionCookie(w, r)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type jobDTO struct {
	RunID        string     `json:"run_id"`
	Repo         string     `json:"repo"`
	Name         string     `json:"name"`
	Branch       string     `json:"branch"`
	SHA          string     `json:"sha"`
	ShortSHA     string     `json:"short_sha"`
	CommitAuthor string     `json:"commit_author"`
	Status       string     `json:"status"`
	Msg          string     `json:"msg"`
	StartAt      *time.Time `json:"start_at,omitempty"`
	EndAt        *time.Time `json:"end_at,omitempty"`
	DurationMs   int64      `json:"duration_ms"`
	HasLog       bool       `json:"has_log"`
}

func toJobDTO(now time.Time, j core.Job) jobDTO {
	dto := jobDTO{
		RunID:        j.RunID,
		Repo:         j.Repo,
		Name:         j.Name,
		Branch:       j.Branch,
		SHA:          j.SHA,
		ShortSHA:     core.ShortSHA(j.SHA),
		CommitAuthor: strings.TrimSpace(j.CommitAuthor),
		Status:       j.Status,
		Msg:          j.Msg,
		HasLog:       strings.TrimSpace(j.LogPath) != "",
	}
	if !j.Start.IsZero() {
		start := j.Start.UTC()
		dto.StartAt = &start
		end := now
		if !j.End.IsZero() {
			e := j.End.UTC()
			dto.EndAt = &e
			end = e
		}
		if d := end.Sub(start); d >= 0 {
			dto.DurationMs = d.Milliseconds()
		}
	}
	return dto
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	data, err := assetsFS.ReadFile("assets/index.html")
	if err != nil {
		http.Error(w, "failed to load ui", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	user := strings.TrimSpace(r.Header.Get("Cf-Access-Authenticated-User-Email"))
	if s.auth != nil {
		if email, ok := s.auth.sessionEmail(r); ok {
			user = email
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":       core.Version,
		"can_control":   s.cfg.OnRestart != nil || s.cfg.OnCancel != nil,
		"auth_required": s.auth != nil,
		"user":          user,
		"server_time":   time.Now().UTC(),
	})
}

func (s *Server) handleRepos(w http.ResponseWriter, r *http.Request) {
	seen := make(map[string]struct{})
	if localRepos, err := listLocalReposIn(s.cfg.RootDir); err == nil {
		for _, repo := range localRepos {
			if repo != "" {
				seen[repo] = struct{}{}
			}
		}
	}
	if s.cfg.DbRepo != nil {
		if jobs, err := s.cfg.DbRepo.ListJob(core.JobFilter{Limit: maxJobsLimit}); err == nil {
			for _, j := range jobs {
				if repo := strings.TrimSpace(j.Repo); repo != "" {
					seen[repo] = struct{}{}
				}
			}
		}
	}
	repos := make([]string, 0, len(seen))
	for repo := range seen {
		repos = append(repos, repo)
	}
	sort.Strings(repos)
	writeJSON(w, http.StatusOK, map[string]any{"repos": repos})
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	if s.cfg.DbRepo == nil {
		writeJSONError(w, http.StatusInternalServerError, "database repository is not configured")
		return
	}
	q := r.URL.Query()
	repo := strings.TrimSpace(q.Get("repo"))
	status := strings.ToLower(strings.TrimSpace(q.Get("status")))
	branch := strings.TrimSpace(q.Get("branch"))
	search := strings.ToLower(strings.TrimSpace(q.Get("q")))

	limit := defaultJobsLimit
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = min(parsed, maxJobsLimit)
		}
	}

	queryLimit := limit
	if search != "" {
		queryLimit = maxJobsLimit
	}

	jobs, err := s.cfg.DbRepo.ListJob(core.JobFilter{
		Repo:   repo,
		Branch: branch,
		Status: status,
		Limit:  queryLimit,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	now := time.Now().UTC()
	out := make([]jobDTO, 0, min(len(jobs), limit))
	for _, j := range jobs {
		if search != "" && !jobMatchesSearch(j, search) {
			continue
		}
		out = append(out, toJobDTO(now, j))
		if len(out) >= limit {
			break
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"jobs":        out,
		"server_time": now,
	})
}

func jobMatchesSearch(j core.Job, query string) bool {
	return strings.Contains(strings.ToLower(j.Repo), query) ||
		strings.Contains(strings.ToLower(j.Name), query) ||
		strings.Contains(strings.ToLower(j.Branch), query) ||
		strings.Contains(strings.ToLower(j.SHA), query) ||
		strings.Contains(strings.ToLower(j.CommitAuthor), query) ||
		strings.Contains(strings.ToLower(j.Status), query) ||
		strings.Contains(strings.ToLower(j.RunID), query)
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	job, ok := s.loadJobOrRespond(w, r.PathValue("run_id"))
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"job":         toJobDTO(time.Now().UTC(), job),
		"server_time": time.Now().UTC(),
	})
}

func (s *Server) handleJobLog(w http.ResponseWriter, r *http.Request) {
	job, ok := s.loadJobOrRespond(w, r.PathValue("run_id"))
	if !ok {
		return
	}
	logPath, err := resolveSafeLogPath(s.cfg.RootDir, job.LogPath)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "job log unavailable")
		return
	}
	s.serveLogSnapshot(w, r, logPath)
}

func (s *Server) handleJobLogStream(w http.ResponseWriter, r *http.Request) {
	runID := strings.TrimSpace(r.PathValue("run_id"))
	job, ok := s.loadJobOrRespond(w, runID)
	if !ok {
		return
	}

	resolvePath := func() (string, core.Job, error) {
		latest, err := s.cfg.DbRepo.JobByRunID(runID)
		if err != nil {
			return "", job, err
		}
		if latest.RunID != "" {
			job = latest
		}
		if strings.TrimSpace(job.LogPath) == "" {
			return "", job, nil
		}
		safe, err := resolveSafeLogPath(s.cfg.RootDir, job.LogPath)
		if err != nil {
			return "", job, err
		}
		return safe, job, nil
	}

	s.streamLogSSE(w, r, resolvePath, true)
}

func (s *Server) handleCILog(w http.ResponseWriter, r *http.Request) {
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	if repo == "" {
		writeJSONError(w, http.StatusBadRequest, "repo query parameter is required")
		return
	}
	candidate := filepath.Join(s.cfg.RootDir, "logs", core.ToLocalRepo(repo), "ci.log")
	logPath, err := resolveSafeLogPath(s.cfg.RootDir, candidate)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid repo")
		return
	}
	s.serveLogSnapshot(w, r, logPath)
}

func (s *Server) handleCILogStream(w http.ResponseWriter, r *http.Request) {
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	if repo == "" {
		writeJSONError(w, http.StatusBadRequest, "repo query parameter is required")
		return
	}
	candidate := filepath.Join(s.cfg.RootDir, "logs", core.ToLocalRepo(repo), "ci.log")
	logPath, err := resolveSafeLogPath(s.cfg.RootDir, candidate)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid repo")
		return
	}
	s.streamLogSSE(w, r, func() (string, core.Job, error) {
		return logPath, core.Job{}, nil
	}, false)
}

func (s *Server) handleRestartJob(w http.ResponseWriter, r *http.Request) {
	if s.cfg.OnRestart == nil {
		writeJSONError(w, http.StatusNotImplemented, "read-only web mode; start refci with --web to enable restart/cancel")
		return
	}
	job, ok := s.loadJobOrRespond(w, r.PathValue("run_id"))
	if !ok {
		return
	}
	if job.Status != core.StatusFinished && job.Status != core.StatusFailed && job.Status != core.StatusCanceled {
		writeJSONError(w, http.StatusConflict, "only finished, failed, or canceled jobs can be restarted")
		return
	}
	if err := s.cfg.OnRestart(job); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":      true,
		"message": fmt.Sprintf("restart queued for %s/%s@%s", job.Name, job.Branch, core.ShortSHA(job.SHA)),
	})
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	if s.cfg.OnCancel == nil {
		writeJSONError(w, http.StatusNotImplemented, "read-only web mode; start refci with --web to enable restart/cancel")
		return
	}
	job, ok := s.loadJobOrRespond(w, r.PathValue("run_id"))
	if !ok {
		return
	}
	if job.Status != core.StatusRunning && job.Status != core.StatusPending {
		writeJSONError(w, http.StatusConflict, "only running or pending jobs can be canceled")
		return
	}
	if err := s.cfg.OnCancel(job); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":      true,
		"message": fmt.Sprintf("cancel requested for %s/%s@%s", job.Name, job.Branch, core.ShortSHA(job.SHA)),
	})
}

func (s *Server) loadJobOrRespond(w http.ResponseWriter, runID string) (core.Job, bool) {
	if s.cfg.DbRepo == nil {
		writeJSONError(w, http.StatusInternalServerError, "database repository is not configured")
		return core.Job{}, false
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		writeJSONError(w, http.StatusBadRequest, "run_id is required")
		return core.Job{}, false
	}
	job, err := s.cfg.DbRepo.JobByRunID(runID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return core.Job{}, false
	}
	if strings.TrimSpace(job.RunID) == "" {
		writeJSONError(w, http.StatusNotFound, "job not found")
		return core.Job{}, false
	}
	return job, true
}

func (s *Server) serveLogSnapshot(w http.ResponseWriter, r *http.Request, logPath string) {
	f, err := os.Open(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("X-Log-Size", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var offset int64
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 && parsed <= info.Size() {
			offset = parsed
		}
	}

	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Log-Size", strconv.FormatInt(info.Size(), 10))
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(logPath)))
	}
	_, _ = io.Copy(w, f)
}

func (s *Server) streamLogSSE(
	w http.ResponseWriter,
	r *http.Request,
	resolve func() (string, core.Job, error),
	trackJobStatus bool,
) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ctx := r.Context()
	var (
		offset     int64
		prevInfo   os.FileInfo
		lastStatus string
	)

	sendEvent := func(name string, payload any) bool {
		raw, err := json.Marshal(payload)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, raw); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	pump := func() (done bool, writeOK bool) {
		logPath, job, err := resolve()
		if err != nil {
			_ = sendEvent("error", map[string]string{"error": err.Error()})
			return true, false
		}
		if trackJobStatus && job.Status != "" && job.Status != lastStatus {
			lastStatus = job.Status
			if !sendEvent("status", toJobDTO(time.Now().UTC(), job)) {
				return true, false
			}
		}

		if logPath != "" {
			f, err := os.Open(logPath)
			if err == nil {
				info, statErr := f.Stat()
				if statErr == nil {
					reset := prevInfo == nil || !os.SameFile(prevInfo, info) || info.Size() < offset
					if reset {
						offset = 0
					}
					prevInfo = info

					if info.Size() > offset {
						buf := make([]byte, streamChunkSize)
						firstChunk := reset
						for offset < info.Size() {
							n, readErr := f.ReadAt(buf, offset)
							if n > 0 {
								offset += int64(n)
								if !sendEvent("chunk", map[string]any{
									"data":   string(buf[:n]),
									"offset": offset,
									"reset":  firstChunk,
								}) {
									_ = f.Close()
									return true, false
								}
								firstChunk = false
							}
							if readErr != nil {
								break
							}
						}
					} else if reset {
						if !sendEvent("chunk", map[string]any{
							"data":   "",
							"offset": offset,
							"reset":  true,
						}) {
							_ = f.Close()
							return true, false
						}
					}
				}
				_ = f.Close()
			}
		}

		if trackJobStatus && isTerminalStatus(job.Status) {
			_ = sendEvent("done", map[string]any{
				"status": job.Status,
				"offset": offset,
			})
			return true, true
		}
		return false, true
	}

	if done, _ := pump(); done {
		return
	}

	pollTicker := time.NewTicker(s.cfg.PollInterval)
	defer pollTicker.Stop()
	keepaliveTicker := time.NewTicker(s.cfg.KeepaliveInterval)
	defer keepaliveTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-keepaliveTicker.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-pollTicker.C:
			if done, _ := pump(); done {
				return
			}
		}
	}
}

func isTerminalStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case core.StatusFinished, core.StatusFailed, core.StatusCanceled:
		return true
	default:
		return false
	}
}

func resolveSafeLogPath(rootDir, candidate string) (string, error) {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return "", errors.New("empty log path")
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", err
	}
	logsRoot := filepath.Join(absRoot, "logs")
	if resolved, err := filepath.EvalSymlinks(logsRoot); err == nil {
		logsRoot = resolved
	}

	absCandidate := candidate
	if !filepath.IsAbs(absCandidate) {
		absCandidate = filepath.Join(absRoot, absCandidate)
	}
	absCandidate = filepath.Clean(absCandidate)

	evalCandidate := absCandidate
	if resolved, err := filepath.EvalSymlinks(absCandidate); err == nil {
		evalCandidate = resolved
	} else if parentResolved, parentErr := filepath.EvalSymlinks(filepath.Dir(absCandidate)); parentErr == nil {
		evalCandidate = filepath.Join(parentResolved, filepath.Base(absCandidate))
	}

	rel, err := filepath.Rel(logsRoot, evalCandidate)
	if err != nil {
		return "", err
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", errors.New("log path escapes logs directory")
	}
	return evalCandidate, nil
}

func listLocalReposIn(rootDir string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(rootDir, "repos"))
	if err != nil {
		return nil, err
	}
	repos := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := strings.TrimSpace(entry.Name())
		if name == "" || strings.HasPrefix(name, ".") {
			continue
		}
		repos = append(repos, strings.ReplaceAll(name, "--", "/"))
	}
	sort.Strings(repos)
	return repos, nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
