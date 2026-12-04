package tui

import (
	"dexianta/refci/core"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
)

type jobColID int

const (
	colRepo jobColID = iota
	colName
	colBranch
	colSHA
	colAuthor
	colStatus
	colElapsed
	colAgo
)

type jobColSpec struct {
	id    jobColID
	width int // 0 means natural/unpadded width (full default layout trailing column)
}

type jobListLayout struct {
	cols          []jobColSpec
	sep           string
	fullDefault   bool
	compactRepo   bool // show repo basename when org/repo does not fit and basenames are unique
	repoNoSpaces  bool // show "org/repo" instead of "org / repo"
	compactStatus bool // show 4-char status tags on ultra-narrow widths
}

type flexColNeed struct {
	id    jobColID
	minW  int
	wantW int
	prefW int
}

type jobContentStats struct {
	maxRepoSpaced    int
	maxRepoCompact   int
	maxRepoShort     int
	uniqueShortRepos bool
	maxName          int
	maxBranch        int
	maxAuthor        int
	maxElapsed       int
	maxAgo           int
}

func measureJobContent(jobs []core.Job, now time.Time) jobContentStats {
	stats := jobContentStats{
		uniqueShortRepos: true,
	}
	if len(jobs) == 0 {
		stats.maxRepoSpaced = repoColWidth
		stats.maxRepoCompact = repoColWidth
		stats.maxRepoShort = 12
		stats.maxName = actionNameColWidth
		stats.maxBranch = branchColWidth
		stats.maxAuthor = authorColWidth
		stats.maxElapsed = elapsedColWidth
		stats.maxAgo = 7
		return stats
	}

	shortToRepo := make(map[string]string, len(jobs))
	for _, j := range jobs {
		repo := strings.TrimSpace(j.Repo)
		spaced := strings.ReplaceAll(repo, "/", " / ")
		short := repoShortName(repo)
		if repo != "" {
			if prev, exists := shortToRepo[short]; exists && prev != repo {
				stats.uniqueShortRepos = false
			} else {
				shortToRepo[short] = repo
			}
		}
		stats.maxRepoSpaced = max(stats.maxRepoSpaced, ansi.StringWidth(spaced))
		stats.maxRepoCompact = max(stats.maxRepoCompact, ansi.StringWidth(repo))
		stats.maxRepoShort = max(stats.maxRepoShort, ansi.StringWidth(short))
		stats.maxName = max(stats.maxName, ansi.StringWidth(strings.TrimSpace(j.Name)))
		stats.maxBranch = max(stats.maxBranch, ansi.StringWidth(strings.TrimSpace(j.Branch)))
		stats.maxAuthor = max(stats.maxAuthor, ansi.StringWidth(displayCommitAuthor(j.CommitAuthor)))
		stats.maxElapsed = max(stats.maxElapsed, ansi.StringWidth(elapsedForJob(now, j)))
		stats.maxAgo = max(stats.maxAgo, ansi.StringWidth(timeAgo(now, j.Start)))
	}
	return stats
}

func repoShortName(repo string) string {
	trimmed := strings.TrimSpace(repo)
	if idx := strings.LastIndex(trimmed, "/"); idx >= 0 && idx+1 < len(trimmed) {
		return trimmed[idx+1:]
	}
	return trimmed
}

func defaultJobListLayout(showRepo bool) jobListLayout {
	cols := make([]jobColSpec, 0, 8)
	if showRepo {
		cols = append(cols, jobColSpec{id: colRepo, width: repoColWidth})
	}
	cols = append(cols,
		jobColSpec{id: colName, width: actionNameColWidth},
		jobColSpec{id: colBranch, width: branchColWidth},
		jobColSpec{id: colSHA, width: shaColWidth},
		jobColSpec{id: colAuthor, width: authorColWidth},
		jobColSpec{id: colStatus, width: statusColWidth},
		jobColSpec{id: colElapsed, width: elapsedColWidth},
		jobColSpec{id: colAgo, width: 0},
	)
	return jobListLayout{
		cols:        cols,
		sep:         "  ",
		fullDefault: true,
	}
}

// planJobColumns chooses visible columns and widths for the available row width
// (excluding the 2-char selection prefix and outer frame). When width is tight,
// lower-priority columns (author, sha, elapsed, time ago) drop first so repo,
// job name, branch, and status remain legible.
func planJobColumns(availWidth int, showRepo bool, jobs []core.Job, now time.Time) jobListLayout {
	if availWidth <= 0 {
		return defaultJobListLayout(showRepo)
	}

	stats := measureJobContent(jobs, now)
	agoW := max(2, stats.maxAgo)
	if len(jobs) == 0 {
		agoW = 7
	}
	elapsedW := min(elapsedColWidth, max(5, stats.maxElapsed))

	fullDefault := defaultJobListLayout(showRepo)
	if layoutMinWidth(fullDefault, max(agoW, 7)) <= availWidth {
		return fullDefault
	}

	type tierConfig struct {
		cols             []jobColID
		sep              string
		statusW          int
		compactStatus    bool
		repoMin          int
		repoShortMin     int
		nameMin          int
		branchMin        int
		authorMin        int
		allowCompactRepo bool
	}

	withOptionalRepo := func(rest ...jobColID) []jobColID {
		if !showRepo {
			return rest
		}
		out := make([]jobColID, 0, len(rest)+1)
		out = append(out, colRepo)
		return append(out, rest...)
	}

	tiers := []tierConfig{
		// Tier 0: all columns, slightly tightened before dropping author.
		{
			cols:             withOptionalRepo(colName, colBranch, colSHA, colAuthor, colStatus, colElapsed, colAgo),
			sep:              "  ",
			statusW:          8,
			repoMin:          20,
			repoShortMin:     20,
			nameMin:          18,
			branchMin:        10,
			authorMin:        12,
			allowCompactRepo: false,
		},
		// Tier 1: drop author.
		{
			cols:             withOptionalRepo(colName, colBranch, colSHA, colStatus, colElapsed, colAgo),
			sep:              "  ",
			statusW:          8,
			repoMin:          16,
			repoShortMin:     12,
			nameMin:          18,
			branchMin:        10,
			allowCompactRepo: true,
		},
		// Tier 2: drop author and sha.
		{
			cols:             withOptionalRepo(colName, colBranch, colStatus, colElapsed, colAgo),
			sep:              "  ",
			statusW:          8,
			repoMin:          14,
			repoShortMin:     10,
			nameMin:          14,
			branchMin:        6,
			allowCompactRepo: true,
		},
		// Tier 3: drop author, sha, and elapsed.
		{
			cols:             withOptionalRepo(colName, colBranch, colStatus, colAgo),
			sep:              "  ",
			statusW:          8,
			repoMin:          12,
			repoShortMin:     10,
			nameMin:          12,
			branchMin:        6,
			allowCompactRepo: true,
		},
		// Tier 4: core columns only (repo?, name, branch, status) with 2-space gap.
		{
			cols:             withOptionalRepo(colName, colBranch, colStatus),
			sep:              "  ",
			statusW:          8,
			repoMin:          10,
			repoShortMin:     8,
			nameMin:          10,
			branchMin:        6,
			allowCompactRepo: true,
		},
		// Tier 5: core columns with 1-space gap.
		{
			cols:             withOptionalRepo(colName, colBranch, colStatus),
			sep:              " ",
			statusW:          8,
			repoMin:          7,
			repoShortMin:     7,
			nameMin:          8,
			branchMin:        5,
			allowCompactRepo: true,
		},
	}

	for _, tier := range tiers {
		if layout, ok := tryPlanTier(availWidth, tier.cols, tier.sep, tier.statusW, tier.compactStatus, tier.repoMin, tier.repoShortMin, tier.nameMin, tier.branchMin, tier.authorMin, tier.allowCompactRepo, elapsedW, agoW, stats); ok {
			return layout
		}
	}

	// Tier 6 fallback: ultra-narrow terminal with 1-space gap and compact 4-char status.
	coreCols := withOptionalRepo(colName, colBranch, colStatus)
	return fallbackTinyLayout(availWidth, coreCols, stats)
}

func layoutMinWidth(layout jobListLayout, agoWidth int) int {
	total := 0
	for i, c := range layout.cols {
		if i > 0 {
			total += len(layout.sep)
		}
		if c.id == colAgo && c.width == 0 {
			total += agoWidth
		} else {
			total += c.width
		}
	}
	return total
}

func tryPlanTier(
	availWidth int,
	colIDs []jobColID,
	sep string,
	statusW int,
	compactStatus bool,
	repoMin int,
	repoShortMin int,
	nameMin int,
	branchMin int,
	authorMin int,
	allowCompactRepo bool,
	elapsedW int,
	agoW int,
	stats jobContentStats,
) (jobListLayout, bool) {
	fixedWidths := make(map[jobColID]int, len(colIDs))
	fixedSum := len(sep) * max(0, len(colIDs)-1)

	hasRepo := false
	for _, id := range colIDs {
		switch id {
		case colRepo:
			hasRepo = true
		case colSHA:
			fixedWidths[colSHA] = shaColWidth
			fixedSum += shaColWidth
		case colStatus:
			fixedWidths[colStatus] = statusW
			fixedSum += statusW
		case colElapsed:
			fixedWidths[colElapsed] = elapsedW
			fixedSum += elapsedW
		case colAgo:
			fixedWidths[colAgo] = agoW
			fixedSum += agoW
		}
	}

	budget := availWidth - fixedSum
	if budget <= 0 {
		return jobListLayout{}, false
	}

	buildFlex := func(compactRepo bool) []flexColNeed {
		needs := make([]flexColNeed, 0, 4)
		for _, id := range colIDs {
			switch id {
			case colRepo:
				minW := repoMin
				wantW := min(repoColWidth, max(minW, stats.maxRepoCompact))
				prefW := repoColWidth
				if compactRepo {
					minW = repoShortMin
					wantW = min(repoColWidth, max(minW, stats.maxRepoShort))
					prefW = min(repoColWidth, max(wantW, stats.maxRepoShort+2))
				}
				needs = append(needs, flexColNeed{id: colRepo, minW: minW, wantW: wantW, prefW: prefW})
			case colName:
				wantW := min(actionNameColWidth, max(nameMin, stats.maxName))
				needs = append(needs, flexColNeed{id: colName, minW: nameMin, wantW: wantW, prefW: actionNameColWidth})
			case colBranch:
				wantW := min(branchColWidth, max(branchMin, stats.maxBranch))
				needs = append(needs, flexColNeed{id: colBranch, minW: branchMin, wantW: wantW, prefW: branchColWidth})
			case colAuthor:
				wantW := min(authorColWidth, max(authorMin, stats.maxAuthor))
				needs = append(needs, flexColNeed{id: colAuthor, minW: authorMin, wantW: wantW, prefW: authorColWidth})
			}
		}
		return needs
	}

	compactRepo := false
	alloc, ok := allocateFlexWidths(budget, buildFlex(false))
	if !ok {
		if hasRepo && allowCompactRepo && stats.uniqueShortRepos {
			compactRepo = true
			alloc, ok = allocateFlexWidths(budget, buildFlex(true))
		}
		if !ok {
			return jobListLayout{}, false
		}
	} else if hasRepo && allowCompactRepo && stats.uniqueShortRepos && alloc[colRepo] < stats.maxRepoCompact {
		// Full org/repo would still be truncated; switch to unique repo basenames
		// so the saved width can go back to job name and branch.
		if shortAlloc, shortOK := allocateFlexWidths(budget, buildFlex(true)); shortOK {
			compactRepo = true
			alloc = shortAlloc
		}
	}

	repoNoSpaces := false
	if hasRepo && !compactRepo && alloc[colRepo] < stats.maxRepoSpaced {
		repoNoSpaces = true
	}

	cols := make([]jobColSpec, 0, len(colIDs))
	for _, id := range colIDs {
		if w, isFixed := fixedWidths[id]; isFixed {
			cols = append(cols, jobColSpec{id: id, width: w})
		} else {
			cols = append(cols, jobColSpec{id: id, width: alloc[id]})
		}
	}

	return jobListLayout{
		cols:          cols,
		sep:           sep,
		compactRepo:   compactRepo,
		repoNoSpaces:  repoNoSpaces,
		compactStatus: compactStatus,
	}, true
}

func allocateFlexWidths(budget int, needs []flexColNeed) (map[jobColID]int, bool) {
	minSum := 0
	for _, n := range needs {
		minSum += n.minW
	}
	if minSum > budget {
		return nil, false
	}

	widths := make(map[jobColID]int, len(needs))
	for _, n := range needs {
		widths[n.id] = n.minW
	}
	rem := budget - minSum

	// Pass 1: satisfy actual content needs first (round-robin so no single column starves others).
	for rem > 0 {
		progressed := false
		for _, n := range needs {
			if rem == 0 {
				break
			}
			if widths[n.id] < n.wantW {
				widths[n.id]++
				rem--
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}

	// Pass 2: distribute remaining space up to preferred widths.
	for rem > 0 {
		progressed := false
		for _, n := range needs {
			if rem == 0 {
				break
			}
			if widths[n.id] < n.prefW {
				widths[n.id]++
				rem--
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}

	return widths, true
}

func fallbackTinyLayout(availWidth int, coreCols []jobColID, stats jobContentStats) jobListLayout {
	sep := " "
	sepTotal := len(sep) * max(0, len(coreCols)-1)
	statusW := 4
	if availWidth-sepTotal < len(coreCols)+3 {
		statusW = max(1, min(4, availWidth/4))
	}
	flexBudget := max(0, availWidth-sepTotal-statusW)
	flexCols := make([]jobColID, 0, len(coreCols)-1)
	for _, id := range coreCols {
		if id != colStatus {
			flexCols = append(flexCols, id)
		}
	}

	widths := make(map[jobColID]int, len(coreCols))
	widths[colStatus] = statusW
	if len(flexCols) > 0 {
		base := flexBudget / len(flexCols)
		extra := flexBudget % len(flexCols)
		for i, id := range flexCols {
			w := max(1, base)
			if i < extra {
				w++
			}
			widths[id] = w
		}
	}

	cols := make([]jobColSpec, 0, len(coreCols))
	for _, id := range coreCols {
		cols = append(cols, jobColSpec{id: id, width: widths[id]})
	}

	compactRepo := stats.uniqueShortRepos
	return jobListLayout{
		cols:          cols,
		sep:           sep,
		compactRepo:   compactRepo,
		repoNoSpaces:  !compactRepo,
		compactStatus: true,
	}
}

func formatRepoForLayout(repo string, layout jobListLayout) string {
	trimmed := strings.TrimSpace(repo)
	if layout.compactRepo {
		return repoShortName(trimmed)
	}
	if layout.repoNoSpaces {
		return trimmed
	}
	return strings.ReplaceAll(trimmed, "/", " / ")
}

func shortStatusTag(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case core.StatusFinished:
		return "OK"
	case core.StatusFailed:
		return "FAIL"
	case core.StatusRunning:
		return "RUN"
	case core.StatusPending:
		return "PEND"
	case core.StatusCanceled:
		return "CANC"
	default:
		return strings.ToUpper(strings.TrimSpace(v))
	}
}

func fitCell(v string, width int) string {
	s := strings.TrimSpace(v)
	if width <= 0 {
		return s
	}
	if ansi.StringWidth(s) > width {
		tail := "…"
		if width <= 1 {
			tail = ""
		}
		s = ansi.Truncate(s, width, tail)
	}
	if pad := width - ansi.StringWidth(s); pad > 0 {
		s += strings.Repeat(" ", pad)
	}
	return s
}

type verticalLayoutInput struct {
	availHeight     int
	hasRepoHeading  bool
	regionChromeH   int
	helpBarH        int
	globalBarH      int
	itemCount       int
	defaultPageSize int
}

type listVerticalLayout struct {
	showRepoHeading bool
	spaciousRepo    bool
	headerGap       int
	maxRows         int
	spacerLines     int
	showHelpBar     bool
	showGlobalBar   bool
}

// planListVerticalLayout allocates vertical height so the upper part (header,
// repo heading, and job/repo list) always takes priority over lower chrome
// (blank spacer and footer bars) when the terminal is short.
func planListVerticalLayout(in verticalLayoutInput) listVerticalLayout {
	pageSize := in.defaultPageSize
	if pageSize <= 0 {
		pageSize = jobsPerPage
	}
	wantRows := max(1, in.itemCount)

	if in.availHeight <= 0 {
		return listVerticalLayout{
			showRepoHeading: in.hasRepoHeading,
			spaciousRepo:    in.hasRepoHeading,
			headerGap:       1,
			maxRows:         pageSize,
			spacerLines:     6,
			showHelpBar:     true,
			showGlobalBar:   true,
		}
	}

	const (
		headerH      = 1
		maxSpacer    = 5
		minFullRows  = 10
		minHelpRows  = 7
	)

	topSpaciousH := headerH + 1 // header + blank line (repo picker)
	topCompactH := headerH
	if in.hasRepoHeading {
		topSpaciousH = headerH + 4 // header + "" + repo + "" + ""
		topCompactH = headerH + 1  // header + repo
	}

	fullFooterH := in.helpBarH + 1 + in.globalBarH
	helpOnlyFooterH := in.helpBarH

	// 1. Tall window: spacious top, full footer, responsive page size (>= defaultPageSize or all items).
	if capRows := in.availHeight - topSpaciousH - in.regionChromeH - 2 - fullFooterH; capRows >= 1 && capRows >= min(wantRows, pageSize) {
		renderedRows := min(wantRows, capRows)
		used := topSpaciousH + in.regionChromeH + renderedRows + fullFooterH
		return listVerticalLayout{
			showRepoHeading: in.hasRepoHeading,
			spaciousRepo:    in.hasRepoHeading,
			headerGap:       1,
			maxRows:         capRows,
			spacerLines:     min(maxSpacer, max(2, in.availHeight-used)),
			showHelpBar:     true,
			showGlobalBar:   true,
		}
	}

	// 2. Medium window: compact top, full footer, as long as a healthy number of rows fit.
	if capRows := in.availHeight - topCompactH - in.regionChromeH - 1 - fullFooterH; capRows >= 1 && capRows >= min(wantRows, minFullRows) {
		renderedRows := min(wantRows, capRows)
		used := topCompactH + in.regionChromeH + renderedRows + fullFooterH
		return listVerticalLayout{
			showRepoHeading: in.hasRepoHeading,
			spaciousRepo:    false,
			headerGap:       0,
			maxRows:         capRows,
			spacerLines:     min(maxSpacer, max(1, in.availHeight-used)),
			showHelpBar:     true,
			showGlobalBar:   true,
		}
	}

	// 3. Short window: drop the global CTRL+C footer first to preserve list rows.
	if capRows := in.availHeight - topCompactH - in.regionChromeH - 1 - helpOnlyFooterH; capRows >= 1 && capRows >= min(wantRows, minHelpRows) {
		return listVerticalLayout{
			showRepoHeading: in.hasRepoHeading,
			spaciousRepo:    false,
			headerGap:       0,
			maxRows:         capRows,
			spacerLines:     1,
			showHelpBar:     true,
			showGlobalBar:   false,
		}
	}

	// 4. Very short window: drop footer completely so upper content gets the whole height.
	if capRows := in.availHeight - topCompactH - in.regionChromeH; capRows >= 1 {
		return listVerticalLayout{
			showRepoHeading: in.hasRepoHeading,
			spaciousRepo:    false,
			headerGap:       0,
			maxRows:         capRows,
			spacerLines:     0,
			showHelpBar:     false,
			showGlobalBar:   false,
		}
	}

	// 5. Extreme slit: drop repo heading too and keep header + Jobs region at the top.
	capRows := max(1, in.availHeight-headerH-in.regionChromeH)
	return listVerticalLayout{
		showRepoHeading: false,
		spaciousRepo:    false,
		headerGap:       0,
		maxRows:         capRows,
		spacerLines:     0,
		showHelpBar:     false,
		showGlobalBar:   false,
	}
}

func clampTopLines(s string, maxLines int) string {
	if maxLines <= 0 {
		return s
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= maxLines {
		return s
	}
	return strings.Join(lines[:maxLines], "\n")
}
