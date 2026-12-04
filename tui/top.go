package tui

import (
	"context"
	"dexianta/refci/core"
	"errors"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

type topModel struct {
	width         int
	height        int
	now           time.Time
	repo          string
	mode          topViewMode
	pickerEnabled bool
	repos         []string
	selectedRepo  int
	repoListErr   string

	statusCh  <-chan StatusEvent
	dbRepo    core.DbRepo
	rerunCh   chan<- JobRequest
	cancelCh  chan<- JobRequest
	logsModel logsModel
}

type topViewMode int

const (
	topModeLogs topViewMode = iota
	topModeRepoPicker
)

const allReposLabel = "All repositories"

type tickMsg time.Time

func newModel(repo string, dbRepo core.DbRepo, statusCh <-chan StatusEvent, rerunCh chan<- JobRequest, cancelCh chan<- JobRequest) topModel {
	return topModel{
		now:       time.Now(),
		repo:      repo,
		mode:      topModeLogs,
		statusCh:  statusCh,
		dbRepo:    dbRepo,
		rerunCh:   rerunCh,
		cancelCh:  cancelCh,
		logsModel: newLogsModel(dbRepo, repo, rerunCh, cancelCh),
	}
}

func newRepoPickerModel(dbRepo core.DbRepo, statusCh <-chan StatusEvent, rerunCh chan<- JobRequest, cancelCh chan<- JobRequest) topModel {
	m := newModel("", dbRepo, statusCh, rerunCh, cancelCh)
	m.pickerEnabled = true
	return m
}

func Run(ctx context.Context, repo string, dbRepo core.DbRepo, statusCh <-chan StatusEvent, rerunCh chan<- JobRequest, cancelCh chan<- JobRequest) error {
	return runProgram(ctx, newModel(repo, dbRepo, statusCh, rerunCh, cancelCh))
}

func RunRepoPicker(ctx context.Context, dbRepo core.DbRepo, statusCh <-chan StatusEvent, rerunCh chan<- JobRequest, cancelCh chan<- JobRequest) error {
	return runProgram(ctx, newRepoPickerModel(dbRepo, statusCh, rerunCh, cancelCh))
}

func runProgram(ctx context.Context, m topModel) error {
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithContext(ctx), tea.WithoutSignalHandler())
	_, err := p.Run()
	if errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil {
		return nil
	}
	return err
}

func (m topModel) Init() tea.Cmd {
	cmds := []tea.Cmd{tickCmd(), waitStatusCmd(m.statusCh)}
	if m.mode == topModeRepoPicker {
		cmds = append(cmds, loadRepoListCmd())
	} else {
		cmds = append(cmds, m.logsModel.Init())
	}
	return tea.Batch(cmds...)
}

func (m topModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd

	switch msg := msg.(type) {
	case loadRepoListMsg:
		if msg.err != nil {
			m.repoListErr = msg.err.Error()
			m.repos = nil
			m.selectedRepo = 0
			return m, nil
		}
		m.repoListErr = ""
		m.repos = append([]string{""}, msg.repos...)
		if m.selectedRepo >= len(m.repos) {
			m.selectedRepo = len(m.repos) - 1
		}
		return m, nil
	case loadRepoJobsMsg, loadJobLogMsg:
		if m.mode != topModeLogs {
			return m, nil
		}
		m.logsModel, cmd, _ = m.logsModel.Update(msg)
		m.resizeLogs()
		return m, cmd
	case tea.KeyMsg:
		if m.mode == topModeRepoPicker {
			return m.updateRepoPickerKey(msg)
		}
		var handled bool
		m.logsModel, cmd, handled = m.logsModel.Update(msg)
		m.resizeLogs()
		switch msg.String() {
		case "esc", "p", "P":
			if !handled && m.pickerEnabled {
				m.mode = topModeRepoPicker
				return m, loadRepoListCmd()
			}
		case "ctrl+c":
			if !handled {
				return m, tea.Quit
			}
		}
		return m, cmd
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.resizeLogs()
		return m, nil
	case tickMsg:
		m.now = time.Time(msg)
		if m.mode == topModeRepoPicker {
			return m, tickCmd()
		}
		var cmd1 tea.Cmd
		m.logsModel, cmd1, _ = m.logsModel.Update(msg)
		return m, tea.Batch(tickCmd(), cmd1)
	case statusEventMsg:
		m.logsModel, cmd, _ = m.logsModel.Update(msg)
		m.resizeLogs()
		return m, tea.Batch(waitStatusCmd(m.statusCh), cmd)
	}

	return m, cmd
}

func (m topModel) updateRepoPickerKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "up":
		m.selectedRepo = modIdx(m.selectedRepo, len(m.repos), -1)
		return m, nil
	case "down":
		m.selectedRepo = modIdx(m.selectedRepo, len(m.repos), 1)
		return m, nil
	case "r", "R":
		return m, loadRepoListCmd()
	case "enter":
		if len(m.repos) == 0 {
			return m, nil
		}
		repo := m.repos[m.selectedRepo]
		m.repo = repo
		m.mode = topModeLogs
		m.logsModel = newLogsModel(m.dbRepo, repo, m.rerunCh, m.cancelCh)
		m.resizeLogs()
		return m, m.logsModel.Init()
	}
	return m, nil
}

func loadRepoListCmd() tea.Cmd {
	return func() tea.Msg {
		repos, err := core.ListLocalRepos()
		return loadRepoListMsg{repos: repos, err: err}
	}
}

func waitStatusCmd(statusCh <-chan StatusEvent) tea.Cmd {
	if statusCh == nil {
		return nil
	}
	return func() tea.Msg {
		ev, ok := <-statusCh
		if !ok {
			return nil
		}
		return statusEventMsg{
			message: ev.Message,
			inErr:   ev.IsError,
		}
	}
}

func tickCmd() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

var globalFooter = footerBarStyle.Render(
	renderHint("CTRL+C", "quit"),
)

func (m topModel) View() string {
	if m.width == 0 || m.height == 0 {
		return "loading..."
	}

	innerWidth := max(1, m.width-appStyle.GetHorizontalFrameSize())
	header := ansi.Truncate(m.header(), innerWidth, "")
	globalBar := m.globalFooterBar()
	if m.mode == topModeRepoPicker {
		helpBar := m.repoPickerHelp()
		vLayout := m.repoPickerVerticalLayout(helpBar, globalBar)
		parts := []string{header}
		for i := 0; i < vLayout.headerGap; i++ {
			parts = append(parts, "")
		}
		parts = append(parts, m.renderRepoPicker(vLayout.maxRows))
		parts = appendVerticalFooter(parts, vLayout, helpBar, globalBar)
		return clampTopLines(appStyle.Render(strings.Join(parts, "\n")), m.height)
	}

	if m.logsModel.mode != logsModeList {
		return m.logDetailView(m.logsModel.View())
	}

	helpBar := m.logsFooter()
	vLayout := m.jobListVerticalLayout(helpBar, globalBar)
	logs := m.logsModel
	logs.listPageSize = vLayout.maxRows
	body := logs.View()

	repo := m.repo
	if repo == "" {
		repo = allReposLabel
	}
	repoHeading := ansi.Truncate(">> "+repo, innerWidth, "…")

	parts := []string{header}
	if vLayout.showRepoHeading {
		if vLayout.spaciousRepo {
			parts = append(parts, "", sectionTitleStyle.Render(repoHeading), "", "")
		} else {
			parts = append(parts, sectionTitleStyle.Render(repoHeading))
		}
	}
	parts = append(parts, body)
	parts = appendVerticalFooter(parts, vLayout, helpBar, globalBar)
	return clampTopLines(appStyle.Render(strings.Join(parts, "\n")), m.height)
}

func appendVerticalFooter(parts []string, vLayout listVerticalLayout, helpBar, globalBar string) []string {
	if !vLayout.showHelpBar && !vLayout.showGlobalBar {
		return parts
	}
	for i := 0; i < vLayout.spacerLines; i++ {
		parts = append(parts, "")
	}
	switch {
	case vLayout.showHelpBar && vLayout.showGlobalBar:
		parts = append(parts, lipgloss.JoinVertical(lipgloss.Top, helpBar, "", globalBar))
	case vLayout.showHelpBar:
		parts = append(parts, helpBar)
	default:
		parts = append(parts, globalBar)
	}
	return parts
}

func (m topModel) globalFooterBar() string {
	return renderFooterHints(m.logsModel.width, renderHint("CTRL+C", "quit"))
}

func (m topModel) jobListVerticalLayout(helpBar, globalBar string) listVerticalLayout {
	availH := 0
	if m.height > 0 {
		availH = max(1, m.height-appStyle.GetVerticalFrameSize())
	}
	return planListVerticalLayout(verticalLayoutInput{
		availHeight:     availH,
		hasRepoHeading:  true,
		regionChromeH:   m.logsModel.jobListRegionChromeHeight(),
		helpBarH:        lipgloss.Height(helpBar),
		globalBarH:      lipgloss.Height(globalBar),
		itemCount:       len(m.logsModel.jobs),
		defaultPageSize: jobsPerPage,
	})
}

func (m topModel) repoPickerVerticalLayout(helpBar, globalBar string) listVerticalLayout {
	availH := 0
	if m.height > 0 {
		availH = max(1, m.height-appStyle.GetVerticalFrameSize())
	}
	chromeH := regionFocusedStyle.GetVerticalFrameSize() + 2
	if strings.TrimSpace(m.repoListErr) != "" {
		chromeH += 3
	}
	return planListVerticalLayout(verticalLayoutInput{
		availHeight:     availH,
		hasRepoHeading:  false,
		regionChromeH:   chromeH,
		helpBarH:        lipgloss.Height(helpBar),
		globalBarH:      lipgloss.Height(globalBar),
		itemCount:       len(m.repos),
		defaultPageSize: max(1, len(m.repos)),
	})
}

func (m topModel) header() string {
	subHeader := mutedStyle.Render(m.now.Format("2006-01-02 15:04:05 Z07:00"))
	return lipgloss.JoinHorizontal(lipgloss.Top, headerStyle.Render("refci v"+core.Version+"  -  zero-overhead CI"), " ", subHeader)
}

func (m topModel) logDetailView(body string) string {
	footer := lipgloss.JoinVertical(lipgloss.Top, m.logsModel.help(), "", globalFooter)
	header := ansi.Truncate(m.header(), max(1, m.width-appStyle.GetHorizontalFrameSize()), "")
	return appStyle.Render(strings.Join([]string{header, "", body, "", footer}, "\n"))
}

func (m *topModel) resizeLogs() {
	if m.width > 0 {
		m.logsModel.width = max(1, m.width-appStyle.GetHorizontalFrameSize())
	}
	if m.height > 0 {
		m.logsModel.height = max(1, m.height-lipgloss.Height(m.logDetailView(""))+1)
		m.logsModel.listPageSize = m.jobListVerticalLayout(m.logsFooter(), m.globalFooterBar()).maxRows
	}
	m.logsModel.clampLogOffset()
}

func (m topModel) renderRepoPicker(maxRows int) string {
	rowMaxWidth := 0
	repoWidth := 48
	if m.logsModel.width > 0 {
		rowMaxWidth = max(1, m.logsModel.width-regionFocusedStyle.GetHorizontalFrameSize())
		repoWidth = min(48, max(1, rowMaxWidth-2))
	}
	start, end := 0, len(m.repos)
	if maxRows > 0 && len(m.repos) > maxRows {
		start = m.selectedRepo / maxRows * maxRows
		end = min(len(m.repos), start+maxRows)
	}
	lines := make([]string, 0, end-start)
	for i := start; i < end; i++ {
		repo := m.repos[i]
		if repo == "" {
			repo = allReposLabel
		}
		line := fitCell(repo, repoWidth)
		if i == m.selectedRepo {
			lines = append(lines, selectedItemStyle.Render("> "+line))
		} else {
			lines = append(lines, "  "+line)
		}
	}
	if len(lines) == 0 {
		lines = append(lines, mutedStyle.Render("No repos found in ./repos."))
	}

	help := ""
	if errMsg := strings.TrimSpace(m.repoListErr); errMsg != "" {
		if rowMaxWidth > 0 && ansi.StringWidth(errMsg) > rowMaxWidth {
			errMsg = ansi.Truncate(errMsg, rowMaxWidth, "…")
		}
		help = errorStyle.Render(errMsg)
	}
	return renderRegion("Repos", []string{strings.Join(lines, "\n")}, help, true)
}

func (m topModel) repoPickerHelp() string {
	return renderFooterHints(
		m.logsModel.width,
		renderHint("UP/DOWN", "move"),
		renderHint("ENTER", "monitor"),
		renderHint("R", "refresh"),
	)
}

func (m topModel) logsFooter() string {
	if !m.pickerEnabled || m.logsModel.mode != logsModeList {
		return m.logsModel.help()
	}
	return renderFooterHints(
		m.logsModel.width,
		renderHint("UP/DOWN", "move"),
		renderHint("LEFT/RIGHT", "page"),
		renderHint("ENTER", "job log"),
		renderHint("L", "ci log"),
		renderHint("R", "restart"),
		renderHint("C", "cancel"),
		renderHint("ESC/P", "repos"),
	)
}
