package tui

import (
	"dexianta/refci/core"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

func TestLogsPagination(t *testing.T) {
	jobs := make([]core.Job, 45)
	for i := range jobs {
		jobs[i].Name = fmt.Sprintf("job-%03d", i)
		jobs[i].Repo = fmt.Sprintf("repo-%d", i%2)
	}
	m := logsModel{jobs: jobs}

	m, _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRight})
	if m.selected != 20 {
		t.Fatalf("selected = %d, want 20", m.selected)
	}
	view := m.renderJobList()
	if !strings.Contains(view, "Jobs (page 2/3)") || !strings.Contains(view, "job-020") || !strings.Contains(view, "job-039") {
		t.Fatal("second page is not rendered")
	}
	if strings.Contains(view, "job-019") || strings.Contains(view, "job-040") {
		t.Fatal("second page contains jobs from another page")
	}

	m, _, _ = m.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	if m.selected != 40 {
		t.Fatalf("selected = %d, want 40", m.selected)
	}
}

func TestSelectedJobHighlightsEntireRow(t *testing.T) {
	colorProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(0)
	defer lipgloss.SetColorProfile(colorProfile)

	job := core.Job{
		Repo:         "acme/api",
		Name:         "build",
		Branch:       "main",
		SHA:          "123456789",
		CommitAuthor: "Dex",
		Status:       core.StatusFinished,
	}
	otherJob := core.Job{Repo: "acme/web", Name: "test"}
	m := logsModel{jobs: []core.Job{job, otherJob}}
	line := strings.Join([]string{
		fixedCell("acme / api", repoColWidth),
		fixedCell(job.Name, actionNameColWidth),
		fixedCell(job.Branch, branchColWidth),
		fixedCell(core.ShortSHA(job.SHA), shaColWidth),
		fixedCell(job.CommitAuthor, authorColWidth),
		fixedCell(statusTag(job.Status), statusColWidth),
		fixedCell("--", elapsedColWidth),
		"--",
	}, "  ")

	view := m.renderJobList()
	if !strings.Contains(view, selectedItemStyle.Render("> "+line)) {
		t.Fatal("selected style does not cover the entire row")
	}
	styledRepo := actionNameStyle(otherJob.Repo, nil).Render(fixedCell("acme / web", repoColWidth))
	if !strings.Contains(view, styledRepo) {
		t.Fatal("unselected repo is not color styled")
	}
}

func TestRepoPickerModelStartsWithAllJobs(t *testing.T) {
	m := newRepoPickerModel(nil, nil, nil, nil)
	if m.mode != topModeLogs || !m.pickerEnabled || m.repo != "" {
		t.Fatal("bare refci does not start in the all-repositories job view")
	}
}

func TestAllReposCILogUsesSelectedJobRepo(t *testing.T) {
	m := logsModel{jobs: []core.Job{{Repo: "acme/api"}}}
	m, _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'l'}})
	if m.mode != logsModeCI || m.logPath != core.CIActivityLogPath("acme/api") {
		t.Fatal("all-repositories CI log does not use the selected job's repo")
	}
}

func TestRestartJobStatuses(t *testing.T) {
	for _, status := range []string{core.StatusFinished, core.StatusFailed, core.StatusCanceled, core.StatusRunning, core.StatusPending, "unknown"} {
		t.Run(status, func(t *testing.T) {
			ch := make(chan JobRequest, 1)
			job := core.Job{RunID: "original-run", Repo: "acme/api", Name: "build", Branch: "main", SHA: "original-commit", Status: status}
			m := logsModel{jobs: []core.Job{job}, rerunCh: ch}
			m, cmd, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
			allowed := status == core.StatusFinished || status == core.StatusFailed || status == core.StatusCanceled
			if !allowed {
				if cmd != nil || !m.statusInErr {
					t.Fatal("active or unknown job status allowed a restart")
				}
				return
			}
			if cmd == nil {
				t.Fatal("completed job cannot be restarted")
			}
			cmd()
			select {
			case req := <-ch:
				if req.RunID != job.RunID || req.SHA != job.SHA || req.Repo != job.Repo || req.Name != job.Name || req.Branch != job.Branch {
					t.Fatalf("restart changed the selected run: %+v", req)
				}
			default:
				t.Fatal("restart request not delivered")
			}
		})
	}
}

func sampleJobsForLayoutTest(now time.Time) []core.Job {
	return []core.Job{
		{
			Repo:         "causalfoundry/microset",
			Name:         "deploy-push",
			Branch:       "main",
			SHA:          "013b724b9999",
			CommitAuthor: "dexian",
			Status:       core.StatusFinished,
			Start:        now.Add(-5 * time.Minute),
			End:          now.Add(-4*time.Minute - 48*time.Second),
		},
		{
			Repo:         "causalfoundry/charm-api",
			Name:         "ngl-dev-dbmigration",
			Branch:       "dev",
			SHA:          "2a07ba6b1111",
			CommitAuthor: "Moiz Hassan Khan",
			Status:       core.StatusFailed,
			Start:        now.Add(-14 * time.Minute),
			End:          now.Add(-12*time.Minute - 40*time.Second),
		},
		{
			Repo:         "causalfoundry/m2m-charm",
			Name:         "ngl-central-dev",
			Branch:       "main",
			SHA:          "2f6562f72222",
			CommitAuthor: "Moiz Hassan Khan",
			Status:       core.StatusRunning,
			Start:        now.Add(-45 * time.Second),
		},
	}
}

func TestJobListResponsiveColumnsAndFit(t *testing.T) {
	now := time.Now()
	jobs := sampleJobsForLayoutTest(now)

	for _, repo := range []string{"", "causalfoundry/charm-api"} {
		for _, width := range []int{140, 110, 98, 80, 68, 56, 44, 34} {
			name := fmt.Sprintf("all-repos-%d", width)
			if repo != "" {
				name = fmt.Sprintf("single-repo-%d", width)
			}
			t.Run(name, func(t *testing.T) {
				m := newRepoPickerModel(nil, nil, nil, nil)
				if repo != "" {
					m = newModel(repo, nil, nil, nil, nil)
				}
				m.logsModel.jobs = jobs
				next, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: 35})
				m = next.(topModel)

				view := m.View()
				if got := lipgloss.Width(view); got > width {
					t.Fatalf("rendered width %d exceeds terminal width %d\n%s", got, width, ansi.Strip(view))
				}

				plain := ansi.Strip(view)
				// Branch and status are always prioritized and visible.
				if !strings.Contains(plain, "main") || !strings.Contains(plain, "dev") {
					t.Fatalf("branch missing at width %d:\n%s", width, plain)
				}
				if width >= 44 {
					for _, status := range []string{"FINISHED", "FAILED", "RUNNING"} {
						if !strings.Contains(plain, status) {
							t.Fatalf("full status %s missing at width %d:\n%s", status, width, plain)
						}
					}
				} else {
					for _, pair := range [][2]string{{"FINISHED", "OK"}, {"FAILED", "FAIL"}, {"RUNNING", "RUN"}} {
						if !strings.Contains(plain, pair[0]) && !strings.Contains(plain, pair[1]) {
							t.Fatalf("status %s/%s missing at width %d:\n%s", pair[0], pair[1], width, plain)
						}
					}
				}
			})
		}
	}
}

func TestJobListDropsLowerPriorityColumnsFirst(t *testing.T) {
	now := time.Now()
	jobs := sampleJobsForLayoutTest(now)

	// Wide (140 cols): includes author, sha, branch, status, elapsed, time ago.
	m := newRepoPickerModel(nil, nil, nil, nil)
	m.logsModel.jobs = jobs
	next, _ := m.Update(tea.WindowSizeMsg{Width: 140, Height: 35})
	widePlain := ansi.Strip(next.(topModel).View())
	for _, want := range []string{"causalfoundry / microset", "013b724b", "Moiz Hassan Kh", "FINISHED", "FAILED", "1m20s", "5m ago"} {
		if !strings.Contains(widePlain, want) {
			t.Fatalf("wide view missing %q:\n%s", want, widePlain)
		}
	}

	// Medium-small (98 cols): drops author first, keeps status, branch, elapsed, time ago, and wraps footer cleanly.
	next, _ = m.Update(tea.WindowSizeMsg{Width: 98, Height: 35})
	medPlain := ansi.Strip(next.(topModel).View())
	if strings.Contains(medPlain, "Moiz Hassan") {
		t.Fatalf("98-col view should drop author column:\n%s", medPlain)
	}
	for _, want := range []string{"deploy-push", "ngl-dev-dbmigration", "main", "dev", "FINISHED", "FAILED", "1m20s", "5m ago", "repos"} {
		if !strings.Contains(medPlain, want) {
			t.Fatalf("98-col view missing %q:\n%s", want, medPlain)
		}
	}

	// Half-screen (80 cols): drops author and sha, shortens unique org/repo to basename, keeps status/branch/elapsed/ago.
	next, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 35})
	smallPlain := ansi.Strip(next.(topModel).View())
	for _, dropped := range []string{"Moiz Hassan", "013b724b", "2a07ba6b"} {
		if strings.Contains(smallPlain, dropped) {
			t.Fatalf("80-col view should drop %q:\n%s", dropped, smallPlain)
		}
	}
	for _, want := range []string{"microset", "charm-api", "m2m-charm", "ngl-dev-dbmigration", "main", "dev", "FINISHED", "FAILED", "1m20s", "5m ago"} {
		if !strings.Contains(smallPlain, want) {
			t.Fatalf("80-col view missing %q:\n%s", want, smallPlain)
		}
	}

	// Narrow (56 cols): focuses on core columns (repo, name, branch, status).
	next, _ = m.Update(tea.WindowSizeMsg{Width: 56, Height: 35})
	narrowPlain := ansi.Strip(next.(topModel).View())
	if strings.Contains(narrowPlain, "5m ago") || strings.Contains(narrowPlain, "1m20s") {
		t.Fatalf("56-col view should drop elapsed and time ago:\n%s", narrowPlain)
	}
	for _, want := range []string{"microset", "charm-api", "main", "dev", "FINISHED", "FAILED", "RUNNING"} {
		if !strings.Contains(narrowPlain, want) {
			t.Fatalf("56-col view missing %q:\n%s", want, narrowPlain)
		}
	}
}

func TestJobListPreservesOrgWhenRepoBasenamesCollide(t *testing.T) {
	now := time.Now()
	jobs := []core.Job{
		{
			Repo:   "acme/service-api-long-name",
			Name:   "deploy",
			Branch: "main",
			Status: core.StatusFinished,
			Start:  now.Add(-3 * time.Minute),
			End:    now.Add(-2 * time.Minute),
		},
		{
			Repo:   "beta/service-api-long-name",
			Name:   "deploy",
			Branch: "dev",
			Status: core.StatusFailed,
			Start:  now.Add(-4 * time.Minute),
			End:    now.Add(-3 * time.Minute),
		},
	}

	layout := planJobColumns(72, true, jobs, now)
	if layout.compactRepo {
		t.Fatal("compactRepo should be false when different orgs share the same repo basename")
	}
}

func TestJobListResponsiveVerticalHeightAndPriority(t *testing.T) {
	now := time.Now()
	jobs := make([]core.Job, 40)
	for i := range jobs {
		jobs[i] = core.Job{
			Repo:         "causalfoundry/charm-api",
			Name:         fmt.Sprintf("job-%02d", i),
			Branch:       "main",
			SHA:          "013b724b9999",
			CommitAuthor: "dexian",
			Status:       core.StatusFinished,
			Start:        now.Add(-time.Duration(i+1) * time.Minute),
			End:          now.Add(-time.Duration(i) * time.Minute),
		}
	}

	for _, size := range []struct{ width, height int }{
		{120, 50},
		{120, 36},
		{98, 28},
		{80, 24},
		{80, 20},
		{80, 16},
		{80, 12},
		{80, 8},
		{60, 6},
	} {
		t.Run(fmt.Sprintf("%dx%d", size.width, size.height), func(t *testing.T) {
			m := newRepoPickerModel(nil, nil, nil, nil)
			m.logsModel.jobs = jobs
			next, _ := m.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
			m = next.(topModel)

			view := m.View()
			if gotW := lipgloss.Width(view); gotW > size.width {
				t.Fatalf("rendered width %d exceeds %d", gotW, size.width)
			}
			if gotH := lipgloss.Height(view); gotH > size.height {
				t.Fatalf("rendered height %d exceeds %d\n%s", gotH, size.height, ansi.Strip(view))
			}

			plain := ansi.Strip(view)
			// Upper part (header, Jobs section, newest job) always stays visible.
			if !strings.Contains(plain, "refci v") {
				t.Fatalf("header missing at %dx%d:\n%s", size.width, size.height, plain)
			}
			if !strings.Contains(plain, "Jobs (page 1/") || !strings.Contains(plain, "job-00") {
				t.Fatalf("upper job list missing at %dx%d:\n%s", size.width, size.height, plain)
			}

			// Tall window expands page size and keeps full footer.
			if size.height >= 50 {
				if !strings.Contains(plain, "job-24") || !strings.Contains(plain, "CTRL+C") || !strings.Contains(plain, "UP/DOWN") {
					t.Fatalf("tall window should expand rows and show full footer:\n%s", plain)
				}
			}
			// Very short window drops lower footer so upper job rows get priority.
			if size.height <= 14 {
				if strings.Contains(plain, "CTRL+C") || strings.Contains(plain, "UP/DOWN") {
					t.Fatalf("very short window %dx%d should shed footer to prioritize upper part:\n%s", size.width, size.height, plain)
				}
			}
		})
	}

	// Verify dynamic pagination matches the visible page size on a short window.
	m := newRepoPickerModel(nil, nil, nil, nil)
	m.logsModel.jobs = jobs
	next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 14})
	m = next.(topModel)
	pageSize := m.logsModel.jobPageSize()
	if pageSize <= 0 || pageSize >= jobsPerPage {
		t.Fatalf("expected reduced page size for 14-row window, got %d", pageSize)
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRight})
	m = next.(topModel)
	if m.logsModel.selected != pageSize {
		t.Fatalf("right page selected=%d, want %d", m.logsModel.selected, pageSize)
	}
	plain := ansi.Strip(m.View())
	if !strings.Contains(plain, "Jobs (page 2/") || !strings.Contains(plain, fmt.Sprintf("job-%02d", pageSize)) {
		t.Fatalf("second page did not advance by dynamic pageSize %d:\n%s", pageSize, plain)
	}
}

func TestRepoPickerResponsiveVerticalHeight(t *testing.T) {
	m := newRepoPickerModel(nil, nil, nil, nil)
	m.mode = topModeRepoPicker
	m.repos = make([]string, 25)
	for i := range m.repos {
		if i > 0 {
			m.repos[i] = fmt.Sprintf("acme/repo-%02d", i)
		}
	}
	for _, height := range []int{40, 20, 12, 8} {
		next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: height})
		m = next.(topModel)
		view := m.View()
		if gotH := lipgloss.Height(view); gotH > height {
			t.Fatalf("repo picker height %d exceeds %d\n%s", gotH, height, ansi.Strip(view))
		}
		plain := ansi.Strip(view)
		if !strings.Contains(plain, "refci v") || !strings.Contains(plain, allReposLabel) {
			t.Fatalf("repo picker upper part missing at height %d:\n%s", height, plain)
		}
	}
}
