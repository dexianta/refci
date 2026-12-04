package tui

import (
	"dexianta/refci/core"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

type logsViewMode int

const (
	logsModeList logsViewMode = iota
	logsModeDetail
	logsModeCI
)

const (
	jobsLimit   = 100
	jobsPerPage = 20
)

type logsModel struct {
	dbRepo   core.DbRepo
	repo     string
	rerunCh  chan<- JobRequest
	cancelCh chan<- JobRequest

	jobs     []core.Job
	selected int

	actionNameColors map[string]lipgloss.Color

	mode         logsViewMode
	logPath      string
	logRows      []string
	width        int
	height       int
	listPageSize int

	logOffset  int
	logColumn  int
	logFollow  bool
	logSize    int64
	logInfo    os.FileInfo
	logLoading bool
	logRequest int
	logError   string
	logQuery   string
	logInput   string
	searching  bool
	logMatches []int
	logMatch   int

	statusMsg   string
	statusInErr bool
	jobsLoadErr bool
}

func newLogsModel(dbRepo core.DbRepo, repo string, rerunCh chan<- JobRequest, cancelCh chan<- JobRequest) logsModel {
	return logsModel{
		dbRepo:   dbRepo,
		repo:     repo,
		rerunCh:  rerunCh,
		cancelCh: cancelCh,
		mode:     logsModeList,
	}
}

func (m logsModel) Init() tea.Cmd {
	return loadRepoJobsCmd(m.dbRepo, m.repo)
}

func loadRepoJobsCmd(dbRepo core.DbRepo, repo string) tea.Cmd {
	return func() tea.Msg {
		jobs, err := dbRepo.ListJob(core.JobFilter{Repo: repo, Limit: jobsLimit})
		if err != nil {
			return loadRepoJobsMsg{
				repo: repo,
				jobs: jobs,
				err:  err,
			}
		}
		jobNames, namesErr := dbRepo.ListJobNames(repo)
		if namesErr != nil {
			jobNames = nil
		}
		return loadRepoJobsMsg{
			repo:     repo,
			jobs:     jobs,
			jobNames: jobNames,
			err:      nil,
		}
	}
}

func requestRerunCmd(ch chan<- JobRequest, req JobRequest) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		select {
		case ch <- req:
			return statusEventMsg{
				message: fmt.Sprintf("restart queued for %s/%s@%s", req.Name, req.Branch, core.ShortSHA(req.SHA)),
				inErr:   false,
			}
		default:
			return statusEventMsg{
				message: "restart queue is full, try again",
				inErr:   true,
			}
		}
	}
}

func requestCancelCmd(ch chan<- JobRequest, req JobRequest) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		select {
		case ch <- req:
			return statusEventMsg{
				message: fmt.Sprintf("cancel requested for %s/%s@%s", req.Name, req.Branch, core.ShortSHA(req.SHA)),
				inErr:   false,
			}
		default:
			return statusEventMsg{
				message: "cancel queue is full, try again",
				inErr:   true,
			}
		}
	}
}

func (m logsModel) Update(msg tea.Msg) (logsModel, tea.Cmd, bool) {
	switch mg := msg.(type) {
	case loadRepoJobsMsg:
		if mg.repo != m.repo {
			return m, nil, true
		}
		if mg.err != nil {
			m.statusInErr = true
			m.statusMsg = mg.err.Error()
			m.jobsLoadErr = true
			return m, nil, true
		}
		m.jobs = mg.jobs
		if len(mg.jobNames) > 0 {
			m.actionNameColors = buildActionNameColors(mg.jobNames)
		}
		if len(m.jobs) == 0 {
			m.selected = 0
		} else if m.selected >= len(m.jobs) {
			m.selected = len(m.jobs) - 1
		}
		if m.jobsLoadErr && m.statusInErr {
			m.statusMsg = ""
			m.statusInErr = false
		}
		m.jobsLoadErr = false
		return m, nil, true

	case loadJobLogMsg:
		if (m.mode != logsModeDetail && m.mode != logsModeCI) || mg.path != m.logPath || mg.request != m.logRequest {
			return m, nil, true
		}
		m.logLoading = false
		if mg.err != nil {
			m.logError = mg.err.Error()
			return m, nil, true
		}
		m.applyLogUpdate(mg)
		return m, nil, true
	case statusEventMsg:
		m.statusInErr = mg.inErr
		m.statusMsg = strings.TrimSpace(mg.message)
		return m, nil, true

	case tickMsg:
		if (m.mode == logsModeDetail || m.mode == logsModeCI) && strings.TrimSpace(m.logPath) != "" {
			cmd := m.refreshLog()
			return m, cmd, true
		}
		return m, loadRepoJobsCmd(m.dbRepo, m.repo), true

	case tea.KeyMsg:
		if m.mode == logsModeDetail || m.mode == logsModeCI {
			return m.updateLogKey(mg)
		}

		switch mg.String() {
		case "up":
			m.selected = modIdx(m.selected, len(m.jobs), -1)
			return m, nil, true
		case "down":
			m.selected = modIdx(m.selected, len(m.jobs), 1)
			return m, nil, true
		case "left", "pgup":
			pageSize := m.jobPageSize()
			if m.selected/pageSize > 0 {
				m.selected = max(0, m.selected-pageSize)
			}
			return m, nil, true
		case "right", "pgdown":
			pageSize := m.jobPageSize()
			if len(m.jobs) > 0 && m.selected/pageSize < (len(m.jobs)-1)/pageSize {
				m.selected = min(len(m.jobs)-1, m.selected+pageSize)
			}
			return m, nil, true
		case "enter":
			if len(m.jobs) == 0 {
				return m, nil, true
			}
			cmd := m.openLog(logsModeDetail, m.jobs[m.selected].LogPath)
			return m, cmd, true
		case "l", "L":
			repo := m.repo
			if repo == "" {
				if len(m.jobs) == 0 {
					return m, nil, true
				}
				repo = m.jobs[m.selected].Repo
			}
			cmd := m.openLog(logsModeCI, core.CIActivityLogPath(repo))
			return m, cmd, true
		case "r":
			if len(m.jobs) == 0 {
				return m, nil, true
			}
			job := m.jobs[m.selected]
			if job.Status != core.StatusFinished && job.Status != core.StatusFailed && job.Status != core.StatusCanceled {
				m.statusInErr = true
				m.statusMsg = "select a finished/failed/canceled job to restart"
				return m, nil, true
			}
			return m, requestRerunCmd(m.rerunCh, JobRequest{
				RunID:  job.RunID,
				Repo:   job.Repo,
				Name:   job.Name,
				Branch: job.Branch,
				SHA:    job.SHA,
			}), true
		case "c":
			if len(m.jobs) == 0 {
				return m, nil, true
			}
			job := m.jobs[m.selected]
			if job.Status != core.StatusRunning && job.Status != core.StatusPending {
				m.statusInErr = true
				m.statusMsg = "select a running/pending job to cancel"
				return m, nil, true
			}
			return m, requestCancelCmd(m.cancelCh, JobRequest{
				RunID:  job.RunID,
				Repo:   job.Repo,
				Name:   job.Name,
				Branch: job.Branch,
				SHA:    job.SHA,
			}), true
		}
	}

	return m, nil, false
}

func (m logsModel) View() string {
	if m.mode != logsModeList {
		return m.renderLogDetail()
	}
	return m.renderJobList()
}

func (m logsModel) help() string {
	if m.mode == logsModeDetail || m.mode == logsModeCI {
		if m.searching {
			return footerBarStyle.Width(max(1, m.width-footerBarStyle.GetHorizontalFrameSize())).Render(
				"Type to search · Enter find · Esc cancel\nCtrl-U clear · Ctrl-C quit",
			)
		}
		return footerBarStyle.Width(max(1, m.width-footerBarStyle.GetHorizontalFrameSize())).Render(
			"↑/↓ scroll · Ctrl-U/D half page · PgUp/PgDn page\n/ search · n/N next/prev · G end/follow · Esc back",
		)
	}

	hints := []string{
		renderHint("UP/DOWN", "move"),
		renderHint("LEFT/RIGHT", "page"),
		renderHint("ENTER", "job log"),
		renderHint("L", "ci log"),
		renderHint("R", "restart"),
		renderHint("C", "cancel"),
	}
	return renderFooterHints(m.width, hints...)
}

const (
	repoColWidth       = 24
	actionNameColWidth = 22
	branchColWidth     = 12
	shaColWidth        = 8
	authorColWidth     = 14
	statusColWidth     = 9
	elapsedColWidth    = 7
)

func (m logsModel) jobPageSize() int {
	if m.listPageSize > 0 {
		return m.listPageSize
	}
	return jobsPerPage
}

func (m logsModel) jobListRegionChromeHeight() int {
	// Top border (1) + title line (1) + blank line (1).
	h := regionFocusedStyle.GetVerticalFrameSize() + 2
	if strings.TrimSpace(m.statusMsg) != "" {
		// renderRegion appends two blank lines and the single-line status message.
		h += 3
	}
	return h
}

func (m logsModel) jobListContentWidth() int {
	if m.width <= 0 {
		return 0
	}
	// Inside regionFocusedStyle padding, each row has a 2-char selection prefix.
	return max(1, m.width-regionFocusedStyle.GetHorizontalFrameSize()-2)
}

func (m logsModel) renderJobList() string {
	pageSize := m.jobPageSize()
	start := m.selected / pageSize * pageSize
	end := min(len(m.jobs), start+pageSize)
	lines := make([]string, 0, end-start)
	now := time.Now()
	contentWidth := m.jobListContentWidth()
	layout := planJobColumns(contentWidth, m.repo == "", m.jobs, now)
	formatCell := fitCell
	if layout.fullDefault {
		formatCell = fixedCell
	}
	rowMaxWidth := 0
	if m.width > 0 {
		rowMaxWidth = max(1, m.width-regionFocusedStyle.GetHorizontalFrameSize())
	}

	for i, j := range m.jobs[start:end] {
		selected := start+i == m.selected
		cells := make([]string, 0, len(layout.cols))
		for _, col := range layout.cols {
			switch col.id {
			case colRepo:
				cell := formatCell(formatRepoForLayout(j.Repo, layout), col.width)
				if !selected {
					cell = actionNameStyle(j.Repo, nil).Render(cell)
				}
				cells = append(cells, cell)
			case colName:
				cell := formatCell(j.Name, col.width)
				if !selected && strings.TrimSpace(j.Name) != "" {
					cell = actionNameStyle(j.Name, m.actionNameColors).Render(cell)
				}
				cells = append(cells, cell)
			case colBranch:
				cells = append(cells, formatCell(j.Branch, col.width))
			case colSHA:
				cells = append(cells, formatCell(core.ShortSHA(j.SHA), col.width))
			case colAuthor:
				cells = append(cells, formatCell(displayCommitAuthor(j.CommitAuthor), col.width))
			case colStatus:
				tag := statusTag(j.Status)
				if layout.compactStatus {
					tag = shortStatusTag(j.Status)
				}
				cell := formatCell(tag, col.width)
				if !selected {
					cell = statusStyle(j.Status).Render(cell)
				}
				cells = append(cells, cell)
			case colElapsed:
				cells = append(cells, formatCell(elapsedForJob(now, j), col.width))
			case colAgo:
				ago := timeAgo(now, j.Start)
				if col.width > 0 {
					ago = formatCell(ago, col.width)
				}
				cells = append(cells, ago)
			}
		}
		line := strings.Join(cells, layout.sep)

		if selected {
			row := "> " + line
			if rowMaxWidth > 0 {
				row = ansi.Truncate(row, rowMaxWidth, "")
			}
			lines = append(lines, selectedItemStyle.Render(row))
		} else {
			row := "  " + line
			if rowMaxWidth > 0 {
				row = ansi.Truncate(row, rowMaxWidth, "")
			}
			lines = append(lines, row)
		}
	}
	if len(lines) == 0 {
		lines = append(lines, mutedStyle.Render("No jobs yet."))
	}

	help := ""
	if m.statusMsg != "" {
		msg := m.statusMsg
		if rowMaxWidth > 0 && ansi.StringWidth(msg) > rowMaxWidth {
			msg = ansi.Truncate(msg, rowMaxWidth, "…")
		}
		if m.statusInErr {
			help = errorStyle.Render(msg)
		} else {
			help = successStyle.Render(msg)
		}
	}

	pageCount := max(1, (len(m.jobs)+pageSize-1)/pageSize)
	title := fmt.Sprintf("Jobs (page %d/%d)", start/pageSize+1, pageCount)
	if rowMaxWidth > 0 && ansi.StringWidth(title) > rowMaxWidth {
		title = ansi.Truncate(title, rowMaxWidth, "…")
	}
	return renderRegion(title, []string{strings.Join(lines, "\n")}, help, true)
}

func actionNameStyle(name string, assigned map[string]lipgloss.Color) lipgloss.Style {
	color := actionNameColor(name, assigned)
	if color == lipgloss.Color("") {
		return lipgloss.NewStyle().Bold(true)
	}
	return lipgloss.NewStyle().
		Foreground(color).
		Bold(true)
}

func actionNameColor(name string, assigned map[string]lipgloss.Color) lipgloss.Color {
	key := strings.TrimSpace(name)
	if color, ok := assigned[key]; ok {
		return color
	}
	return lipgloss.Color(uniqueActionNameColorHex(stableActionNameIndex(key), nil))
}

func buildActionNameColors(names []string) map[string]lipgloss.Color {
	colors := make(map[string]lipgloss.Color, len(names))
	used := make(map[string]struct{}, len(names))
	index := 0
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, exists := colors[name]; exists {
			continue
		}
		hex := uniqueActionNameColorHex(index, used)
		colors[name] = lipgloss.Color(hex)
		used[hex] = struct{}{}
		index++
	}
	return colors
}

func uniqueActionNameColorHex(index int, used map[string]struct{}) string {
	for attempt := 0; attempt < 12; attempt++ {
		hue := math.Mod(24+137.508*float64(index)+19*float64(attempt), 360)
		saturation := 0.68
		lightness := 0.58
		switch attempt % 3 {
		case 1:
			lightness = 0.64
		case 2:
			lightness = 0.52
		}
		hex := hslToHex(hue, saturation, lightness)
		if used == nil {
			return hex
		}
		if _, exists := used[hex]; !exists {
			return hex
		}
	}
	return hslToHex(math.Mod(24+137.508*float64(index), 360), 0.78, 0.5)
}

func stableActionNameIndex(name string) int {
	var hash uint32 = 2166136261
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		hash ^= uint32(r)
		hash *= 16777619
	}
	return int(hash)
}

func hslToHex(h, s, l float64) string {
	r, g, b := hslToRGB(h, s, l)
	return fmt.Sprintf("#%02X%02X%02X", r, g, b)
}

func hslToRGB(h, s, l float64) (int, int, int) {
	c := (1 - math.Abs(2*l-1)) * s
	x := c * (1 - math.Abs(math.Mod(h/60, 2)-1))
	m := l - c/2

	var r1, g1, b1 float64
	switch {
	case h < 60:
		r1, g1, b1 = c, x, 0
	case h < 120:
		r1, g1, b1 = x, c, 0
	case h < 180:
		r1, g1, b1 = 0, c, x
	case h < 240:
		r1, g1, b1 = 0, x, c
	case h < 300:
		r1, g1, b1 = x, 0, c
	default:
		r1, g1, b1 = c, 0, x
	}

	r := int(math.Round((r1 + m) * 255))
	g := int(math.Round((g1 + m) * 255))
	b := int(math.Round((b1 + m) * 255))
	return r, g, b
}

func displayCommitAuthor(v string) string {
	author := strings.TrimSpace(v)
	if author == "" {
		return "-"
	}
	return author
}

func fixedCell(v string, width int) string {
	if width <= 0 {
		return strings.TrimSpace(v)
	}
	r := []rune(strings.TrimSpace(v))
	if len(r) > width {
		r = r[:width]
	}
	s := string(r)
	if pad := width - len(r); pad > 0 {
		s += strings.Repeat(" ", pad)
	}
	return s
}

func statusTag(v string) string {
	switch strings.ToLower(v) {
	case core.StatusFinished:
		return "FINISHED"
	case core.StatusFailed:
		return "FAILED"
	case core.StatusRunning:
		return "RUNNING"
	case core.StatusPending:
		return "PENDING"
	case core.StatusCanceled:
		return "CANCELED"
	default:
		return strings.ToUpper(v)
	}
}

func statusStyle(v string) lipgloss.Style {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case core.StatusRunning:
		return warningStyle
	case core.StatusPending:
		return pendingStyle
	case core.StatusFinished:
		return successStyle
	case core.StatusFailed:
		return errorStyle
	case core.StatusCanceled:
		return mutedStyle
	default:
		return lipgloss.NewStyle()
	}
}

func timeAgo(now, t time.Time) string {
	if t.IsZero() {
		return "--"
	}
	d := now.Sub(t)
	if d < 0 {
		d = -d
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func elapsedForJob(now time.Time, j core.Job) string {
	if j.Start.IsZero() {
		return "--"
	}

	end := j.End
	if end.IsZero() {
		end = now
	}
	return compactDuration(end.Sub(j.Start))
}

func compactDuration(d time.Duration) string {
	if d < 0 {
		d = -d
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		m := d / time.Minute
		s := d % time.Minute / time.Second
		return fmt.Sprintf("%dm%ds", m, s)
	case d < 24*time.Hour:
		h := d / time.Hour
		m := d % time.Hour / time.Minute
		return fmt.Sprintf("%dh%dm", h, m)
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func renderRegion(title string, lines []string, helpText string, focused bool) string {
	style := regionStyle
	if focused {
		style = regionFocusedStyle
	}

	parts := []string{
		sectionTitleStyle.Render(title),
		"",
		strings.Join(lines, "\n\n"),
	}
	if strings.TrimSpace(helpText) != "" {
		parts = append(parts, "", "", mutedStyle.Render(helpText))
	}
	content := lipgloss.JoinVertical(lipgloss.Left, parts...)

	return style.Render(content)
}
