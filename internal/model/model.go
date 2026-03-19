package model

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"qmands/internal/runner"
)

type jobStatus string

const (
	statusPending  jobStatus = "pending"
	statusRunning  jobStatus = "running"
	statusDone     jobStatus = "done"
	statusFailed   jobStatus = "failed"
	statusCanceled jobStatus = "canceled"
)

type job struct {
	ID        int
	Command   string
	Mode      runner.Mode
	Status    jobStatus
	StartedAt time.Time
	EndedAt   time.Time
	Output    strings.Builder
	Err       string
}

type runFinishedMsg struct {
	jobID int
	err   error
}

type runOutputMsg struct {
	jobID int
	text  string
}

type statusMsg struct {
	text string
}

type paneSelection struct {
	active   bool
	dragging bool
	pane     string
	startL   int
	startC   int
	endL     int
	endC     int
}

type model struct {
	input textinput.Model
	vp    viewport.Model

	width  int
	height int

	jobs     []*job
	selected int
	nextID   int
	qOffset  int

	currentMode runner.Mode

	runningID int
	cancel    context.CancelFunc
	events    chan tea.Msg

	shared   *runner.SharedShellRunner
	isolated *runner.IsolatedRunner

	history []historyEntry

	status string
	err    string

	bodyHeight int
	stacked    bool
	queueW     int
	outputW    int
	queueH     int
	outputH    int

	followOutput bool
	outputLines  []string
	selection    paneSelection
	showHelpCard bool
}

var ansiSeqRE = regexp.MustCompile("\\x1b\\[[0-?]*[ -/]*[@-~]|\\x1b\\][^\\a]*(?:\\a|\\x1b\\\\)|\\x1b[@-_]")
var internalNoiseRE = regexp.MustCompile(`__QMANDS_EXIT_|__qmands_status|\\035__QMANDS_|__QMANDS_READY__`)
var internalBlockRE = regexp.MustCompile(`(?is)\{[^\n]*__qman\s*ds_status[^\n]*\n?`)
var internalTokenRE = regexp.MustCompile(`(?is)__QMANDS_EXIT_[^\s\x1d\x1e]*:?\d*`)
var internalLineRE = regexp.MustCompile(`(?im)^.*__qmands?[^\n]*$`)
var internalPrintfLeakRE = regexp.MustCompile(`(?im)^\s*printf\s+['\"]?\\n.*\$\?.*$`)

func New() model {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/bash"
	}

	in := textinput.New()
	in.Placeholder = "Type command and press Enter"
	in.Focus()
	in.CharLimit = 0
	in.Prompt = "> "

	vp := viewport.New(0, 0)
	vp.SetContent("No output yet")
	vp.MouseWheelEnabled = true
	vp.MouseWheelDelta = 2

	m := model{
		input:        in,
		vp:           vp,
		nextID:       1,
		currentMode:  runner.ModeShared,
		events:       make(chan tea.Msg, 256),
		shared:       runner.NewSharedShellRunner(shell),
		isolated:     runner.NewIsolatedRunner(shell),
		status:       "Ready",
		followOutput: true,
	}

	if s, err := loadState(); err == nil {
		m.history = s.History
	}

	return m
}

func (m model) Init() tea.Cmd {
	return m.waitForEvent()
}

func (m model) waitForEvent() tea.Cmd {
	return func() tea.Msg {
		return <-m.events
	}
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	needWait := false

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.updateLayout()
		m.ensureQueueSelectionVisible()
		m.syncViewport()

	case tea.KeyMsg:
		handled := false
		switch msg.String() {
		case "ctrl+c":
			handled = true
			if m.runningID != 0 && m.cancel != nil {
				m.cancel()
				m.status = fmt.Sprintf("Canceled job #%d", m.runningID)
				return m, nil
			}
			_ = m.shared.Close()
			_ = saveState(persistedState{History: m.history})
			return m, tea.Quit
		case "ctrl+q":
			handled = true
			_ = m.shared.Close()
			_ = saveState(persistedState{History: m.history})
			return m, tea.Quit
		case "?":
			handled = true
			m.showHelpCard = !m.showHelpCard
		case "enter":
			handled = true
			command := strings.TrimSpace(m.input.Value())
			if command != "" {
				j := &job{
					ID:      m.nextID,
					Command: command,
					Mode:    m.currentMode,
					Status:  statusPending,
				}
				m.nextID++
				m.jobs = append(m.jobs, j)
				m.selected = len(m.jobs) - 1
				m.input.SetValue("")
				m.err = ""
				m.status = fmt.Sprintf("Queued #%d (%s)", j.ID, j.Mode)
				m.ensureQueueSelectionVisible()
				if m.runningID == 0 {
					cmds = append(cmds, m.runNextCmd())
				}
				m.syncViewport()
			}
		case "up":
			handled = true
			if m.selected > 0 {
				m.selected--
				m.followOutput = true
				m.ensureQueueSelectionVisible()
				m.syncViewport()
			}
		case "down":
			handled = true
			if m.selected < len(m.jobs)-1 {
				m.selected++
				m.followOutput = true
				m.ensureQueueSelectionVisible()
				m.syncViewport()
			}
		case "pgup", "pageup", "ctrl+b":
			handled = true
			m.followOutput = false
			m.vp.PageUp()
		case "pgdown", "pagedown", "ctrl+f":
			handled = true
			m.followOutput = false
			m.vp.PageDown()
		case "ctrl+up":
			handled = true
			m.followOutput = false
			m.vp.LineUp(1)
		case "ctrl+k":
			handled = true
			m.followOutput = false
			m.vp.LineUp(1)
		case "ctrl+down":
			handled = true
			m.followOutput = false
			m.vp.LineDown(1)
		case "ctrl+j":
			handled = true
			m.followOutput = false
			m.vp.LineDown(1)
		case "ctrl+u":
			handled = true
			m.followOutput = false
			m.vp.HalfPageUp()
		case "home":
			handled = true
			m.followOutput = false
			m.vp.GotoTop()
		case "end":
			handled = true
			m.followOutput = true
			m.vp.GotoBottom()
		case "ctrl+d":
			handled = true
			if len(m.jobs) > 0 && m.selected >= 0 && m.selected < len(m.jobs) {
				j := m.jobs[m.selected]
				if j.Status == statusPending {
					m.jobs = append(m.jobs[:m.selected], m.jobs[m.selected+1:]...)
					if m.selected > len(m.jobs)-1 {
						m.selected = max(0, len(m.jobs)-1)
					}
					m.status = fmt.Sprintf("Removed queued job #%d", j.ID)
					m.ensureQueueSelectionVisible()
					m.syncViewport()
				}
			}
		case "ctrl+r":
			handled = true
			if len(m.jobs) > 0 && m.selected >= 0 && m.selected < len(m.jobs) {
				j := m.jobs[m.selected]
				if j.Status == statusFailed || j.Status == statusCanceled || j.Status == statusDone {
					nj := &job{
						ID:      m.nextID,
						Command: j.Command,
						Mode:    j.Mode,
						Status:  statusPending,
					}
					m.nextID++
					m.jobs = append(m.jobs, nj)
					m.selected = len(m.jobs) - 1
					m.followOutput = true
					m.status = fmt.Sprintf("Retried job as #%d", nj.ID)
					m.ensureQueueSelectionVisible()
					if m.runningID == 0 {
						cmds = append(cmds, m.runNextCmd())
					}
				}
			}
		case "ctrl+t":
			handled = true
			if m.currentMode == runner.ModeShared {
				m.currentMode = runner.ModeIsolated
			} else {
				m.currentMode = runner.ModeShared
			}
			m.status = fmt.Sprintf("Next command mode: %s", m.currentMode)
		case "ctrl+y":
			handled = true
			if out := m.selectedJobOutput(); out != "" {
				if err := copyToClipboard(out); err != nil {
					m.err = err.Error()
					m.status = "Copy failed"
				} else {
					m.err = ""
					m.status = "Copied selected output"
				}
			}
		}

		if !handled {
			var icmd tea.Cmd
			m.input, icmd = m.input.Update(msg)
			cmds = append(cmds, icmd)
		}

	case tea.MouseMsg:
		mouse := msg.String()
		if strings.Contains(mouse, "wheel up") || strings.Contains(mouse, "wheel down") {
			pane := m.paneAtY(msg.Y)
			if pane == "queue" {
				if strings.Contains(mouse, "wheel up") {
					m.qOffset = max(0, m.qOffset-2)
				} else {
					m.qOffset = min(m.maxQueueOffset(), m.qOffset+2)
				}
			} else if pane == "output" {
				m.followOutput = false
				if strings.Contains(mouse, "wheel up") {
					m.vp.LineUp(2)
				} else {
					m.vp.LineDown(2)
				}
			}
			break
		}

		if isLeftPress(mouse) {
			pane := m.paneAtY(msg.Y)
			if pane == "" {
				m.selection = paneSelection{}
				break
			}
			if line, col, ok := m.mousePoint(pane, msg.X, msg.Y); ok {
				m.selection = paneSelection{active: true, dragging: true, pane: pane, startL: line, startC: col, endL: line, endC: col}
			} else {
				m.selection = paneSelection{}
			}
			break
		}

		if isLeftDrag(mouse) && m.selection.dragging {
			pane := m.selection.pane
			if line, col, ok := m.mousePoint(pane, msg.X, msg.Y); ok {
				m.selection.endL = line
				m.selection.endC = col
				m.autoScrollWhileSelecting(pane, msg.Y)
			}
			break
		}

		if isLeftRelease(mouse) && m.selection.dragging {
			pane := m.selection.pane
			if line, col, ok := m.mousePoint(pane, msg.X, msg.Y); ok {
				m.selection.endL = line
				m.selection.endC = col
			}
			m.selection.dragging = false
			if text := m.selectionText(); text != "" {
				if err := copyToClipboard(text); err != nil {
					m.err = err.Error()
					m.status = "Copy failed"
				} else {
					m.err = ""
					m.status = fmt.Sprintf("Copied %s selection", pane)
				}
			}
			m.selection.active = false
			m.selection.dragging = false
		}

	case runOutputMsg:
		needWait = true
		if j := m.findJob(msg.jobID); j != nil {
			j.Output.WriteString(sanitizeOutputChunk(msg.text))
			if m.selectedJobID() == j.ID {
				m.syncViewport()
			}
		}

	case runFinishedMsg:
		needWait = true
		j := m.findJob(msg.jobID)
		if j != nil {
			j.EndedAt = time.Now()
			switch {
			case msg.err == nil:
				j.Status = statusDone
				m.err = ""
				m.status = fmt.Sprintf("Job #%d completed", j.ID)
			case msg.err == context.Canceled:
				j.Status = statusCanceled
				j.Err = msg.err.Error()
				m.err = ""
				m.status = fmt.Sprintf("Job #%d canceled", j.ID)
			default:
				j.Status = statusFailed
				j.Err = msg.err.Error()
				m.status = fmt.Sprintf("Job #%d failed", j.ID)
				m.err = msg.err.Error()
			}

			m.history = append(m.history, historyEntry{
				Command:   j.Command,
				Mode:      j.Mode,
				Status:    string(j.Status),
				Timestamp: j.EndedAt,
			})
			if len(m.history) > 200 {
				m.history = m.history[len(m.history)-200:]
			}
			_ = saveState(persistedState{History: m.history})
			m.syncViewport()
		}
		m.runningID = 0
		m.cancel = nil
		cmds = append(cmds, m.runNextCmd())

	case statusMsg:
		needWait = true
		m.status = msg.text
	}

	if needWait {
		cmds = append(cmds, m.waitForEvent())
	}
	return m, tea.Batch(cmds...)
}

func (m *model) runNextCmd() tea.Cmd {
	if m.runningID != 0 {
		return nil
	}

	var next *job
	for _, j := range m.jobs {
		if j.Status == statusPending {
			next = j
			break
		}
	}
	if next == nil {
		return nil
	}

	next.Status = statusRunning
	next.StartedAt = time.Now()
	m.runningID = next.ID
	m.selected = m.indexByID(next.ID)
	m.followOutput = true
	m.ensureQueueSelectionVisible()
	m.syncViewport()

	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel

	go func(j *job) {
		emit := func(s string) {
			m.events <- runOutputMsg{jobID: j.ID, text: s}
		}

		var err error
		switch j.Mode {
		case runner.ModeIsolated:
			err = m.isolated.Execute(ctx, j.Command, emit)
		default:
			err = m.shared.Execute(ctx, j.Command, emit)
		}

		m.events <- runFinishedMsg{jobID: j.ID, err: err}
	}(next)

	return nil
}

func (m model) View() string {
	if m.width == 0 {
		return "Loading..."
	}

	header := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("45")).Render("qmands")
	sub := lipgloss.NewStyle().Foreground(lipgloss.Color("246")).Render("Queue terminal commands like chat")

	queuePane := lipgloss.NewStyle().Width(m.queueInnerWidth()).Height(m.queueInnerHeight()).Border(lipgloss.RoundedBorder()).Render(m.renderQueueWindow(m.queueInnerWidth()))
	outputPane := lipgloss.NewStyle().Width(m.outputInnerWidth()).Height(m.outputInnerHeight()).Border(lipgloss.RoundedBorder()).Render(m.renderOutputWindow(m.outputInnerWidth()))

	modeBadge := lipgloss.NewStyle().Foreground(lipgloss.Color("230")).Background(lipgloss.Color("31")).Padding(0, 1).Render(strings.ToUpper(string(m.currentMode)))
	statusColor := lipgloss.Color("250")
	if m.runningID != 0 {
		statusColor = lipgloss.Color("81")
	}
	if m.err != "" {
		statusColor = lipgloss.Color("203")
	}
	status := lipgloss.NewStyle().Foreground(statusColor).Render(truncate(m.status, max(12, m.width-20)))

	helpText := "Press ? for keys | wheel scrolls hovered pane | drag-select auto-copy"
	help := lipgloss.NewStyle().Foreground(lipgloss.Color("245")).Render(truncate(helpText, max(12, m.width)))

	helpCard := ""
	if m.showHelpCard {
		helpCard = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 1).Render(strings.Join([]string{
			"Keys",
			"Enter: queue command",
			"Ctrl+T: toggle mode",
			"Up/Down: select job",
			"Mouse wheel: scroll hovered pane",
			"PgUp/PgDn: output page",
			"Home/End: output top/bottom",
			"Drag select: auto-copy",
			"Ctrl+Y: copy selected job output",
			"Ctrl+D: delete selected pending",
			"Ctrl+R: retry selected done/failed",
			"Ctrl+C: cancel running (or quit idle)",
			"Ctrl+Q: quit",
			"?: toggle this help",
		}, "\n"))
	}

	inputBar := lipgloss.NewStyle().Border(lipgloss.NormalBorder(), true, false, false, false).Padding(0, 1).Render(m.input.View())

	body := queuePane
	if m.stacked {
		body = lipgloss.JoinVertical(lipgloss.Left, queuePane, outputPane)
	} else {
		body = lipgloss.JoinHorizontal(lipgloss.Top, queuePane, " ", outputPane)
	}
	parts := []string{
		header,
		sub,
		lipgloss.JoinHorizontal(lipgloss.Top, modeBadge, " ", status),
		body,
	}
	if helpCard != "" {
		parts = append(parts, helpCard)
	}
	parts = append(parts,
		inputBar,
		help,
	)
	return lipgloss.JoinVertical(lipgloss.Left, parts...)
}

func (m model) renderQueueWindow(maxWidth int) string {
	rows := m.queueRows(maxWidth)
	height := m.queueInnerHeight()
	start := min(m.qOffset, max(0, len(rows)-height))
	end := min(len(rows), start+height)

	visible := rows[start:end]
	for i := range visible {
		visible[i] = m.applySelectionStyle("queue", start+i, visible[i])
	}
	for len(visible) < height {
		visible = append(visible, "")
	}
	return strings.Join(visible, "\n")
}

func (m model) queueRows(maxWidth int) []string {
	if len(m.jobs) == 0 {
		return []string{"Queue", "", "(no jobs yet)"}
	}

	rows := []string{"Queue", ""}
	for i, j := range m.jobs {
		prefix := "  "
		if i == m.selected {
			prefix = "> "
		}

		line := fmt.Sprintf("%s#%d [%s] (%s) %s", prefix, j.ID, j.Status, j.Mode, j.Command)
		line = truncate(line, max(8, maxWidth))
		rows = append(rows, line)
	}
	return rows
}

func (m model) renderOutputWindow(maxWidth int) string {
	rows := m.outputRows(maxWidth)
	height := m.outputInnerHeight()
	start := min(m.vp.YOffset, max(0, len(rows)-height))
	end := min(len(rows), start+height)

	visible := rows[start:end]
	for i := range visible {
		visible[i] = m.applySelectionStyle("output", start+i, visible[i])
	}
	for len(visible) < height {
		visible = append(visible, "")
	}
	return strings.Join(visible, "\n")
}

func (m *model) ensureQueueSelectionVisible() {
	height := m.queueInnerHeight()
	rows := len(m.queueRows(200))
	maxOffset := max(0, rows-height)

	if len(m.jobs) == 0 {
		m.qOffset = 0
		return
	}

	line := m.selected + 2
	if line < m.qOffset {
		m.qOffset = line
		return
	}
	if line >= m.qOffset+height {
		m.qOffset = line - height + 1
	}
	if m.qOffset > maxOffset {
		m.qOffset = maxOffset
	}
	if m.qOffset < 0 {
		m.qOffset = 0
	}
}

func (m model) maxQueueOffset() int {
	rows := len(m.queueRows(200))
	height := m.queueInnerHeight()
	return max(0, rows-height)
}

func (m *model) updateLayout() {
	if m.width <= 0 || m.height <= 0 {
		return
	}

	// Reserve rows for header/subtitle/status/input/help while using most vertical space.
	fixedRows := 7
	bodyHeight := m.height - fixedRows
	if bodyHeight < 4 {
		bodyHeight = 4
	}
	m.bodyHeight = bodyHeight

	// Keep queue and output vertically stacked so terminal visual selection
	// can target output block without left-pane text contamination.
	m.stacked = true
	m.queueW = m.width
	m.outputW = m.width
	m.queueH = min(max(6, bodyHeight/4), 12)
	m.outputH = max(4, bodyHeight-m.queueH)

	m.input.Width = max(8, m.width-6)
	m.vp.Width = m.outputInnerWidth()
	m.vp.Height = m.outputInnerHeight()
}

func (m model) queueInnerWidth() int {
	return max(8, m.queueW-2)
}

func (m model) queueInnerHeight() int {
	return max(1, m.queueH-2)
}

func (m model) outputInnerWidth() int {
	return max(8, m.outputW-2)
}

func (m model) outputInnerHeight() int {
	return max(1, m.outputH-2)
}

func (m model) paneAtY(y int) string {
	// Layout rows before body: header, subtitle, status.
	bodyStart := 3
	if y < bodyStart {
		return ""
	}
	if y < bodyStart+m.queueH {
		return "queue"
	}
	if y < bodyStart+m.queueH+m.outputH {
		return "output"
	}
	return ""
}

func (m model) paneRows(pane string, width int) []string {
	switch pane {
	case "queue":
		return m.queueRows(width)
	case "output":
		return m.outputRows(width)
	default:
		return nil
	}
}

func (m model) outputRows(maxWidth int) []string {
	if len(m.outputLines) == 0 {
		return []string{"No output yet"}
	}
	rows := make([]string, 0, len(m.outputLines))
	for _, line := range m.outputLines {
		rows = append(rows, truncate(line, max(1, maxWidth)))
	}
	return rows
}

func (m model) applySelectionStyle(pane string, lineIdx int, line string) string {
	if !m.selection.active || m.selection.pane != pane {
		return line
	}
	startL, startC, endL, endC := m.normalizedSelection()
	if lineIdx < startL || lineIdx > endL {
		return line
	}

	r := []rune(line)
	lineLen := len(r)
	from := 0
	to := lineLen
	if lineIdx == startL {
		from = clampInt(startC, 0, lineLen)
	}
	if lineIdx == endL {
		to = clampInt(endC, 0, lineLen)
	}
	if to < from {
		from, to = to, from
	}
	if from == to {
		return line
	}

	left := string(r[:from])
	mid := string(r[from:to])
	right := string(r[to:])
	sel := lipgloss.NewStyle().Background(lipgloss.Color("63")).Foreground(lipgloss.Color("230")).Render(mid)
	return left + sel + right
}

func (m model) normalizedSelection() (int, int, int, int) {
	sl, sc := m.selection.startL, m.selection.startC
	el, ec := m.selection.endL, m.selection.endC
	if el < sl || (el == sl && ec < sc) {
		sl, el = el, sl
		sc, ec = ec, sc
	}
	return sl, sc, el, ec
}

func (m model) selectionText() string {
	if !m.selection.active {
		return ""
	}
	rows := m.paneRows(m.selection.pane, func() int {
		if m.selection.pane == "queue" {
			return m.queueInnerWidth()
		}
		return m.outputInnerWidth()
	}())
	if len(rows) == 0 {
		return ""
	}

	startL, startC, endL, endC := m.normalizedSelection()
	if startL < 0 {
		startL = 0
	}
	if endL >= len(rows) {
		endL = len(rows) - 1
	}
	if startL > endL {
		return ""
	}

	out := make([]string, 0, endL-startL+1)
	for line := startL; line <= endL; line++ {
		r := []rune(rows[line])
		from := 0
		to := len(r)
		if line == startL {
			from = clampInt(startC, 0, len(r))
		}
		if line == endL {
			to = clampInt(endC, 0, len(r))
		}
		if to < from {
			from, to = to, from
		}
		if from == to {
			out = append(out, "")
			continue
		}
		out = append(out, string(r[from:to]))
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n")
}

func (m model) mousePoint(pane string, x, y int) (line, col int, ok bool) {
	bodyStart := 3
	xIn := x - 1
	if xIn < 0 {
		xIn = 0
	}

	switch pane {
	case "queue":
		y0 := bodyStart + 1
		y1 := y0 + m.queueInnerHeight() - 1
		if y < y0 || y > y1 {
			return 0, 0, false
		}
		return m.qOffset + (y - y0), clampInt(xIn, 0, m.queueInnerWidth()), true
	case "output":
		y0 := bodyStart + m.queueH + 1
		y1 := y0 + m.outputInnerHeight() - 1
		if y < y0 || y > y1 {
			return 0, 0, false
		}
		return m.vp.YOffset + (y - y0), clampInt(xIn, 0, m.outputInnerWidth()), true
	default:
		return 0, 0, false
	}
}

func (m *model) autoScrollWhileSelecting(pane string, y int) {
	bodyStart := 3
	if pane == "queue" {
		y0 := bodyStart + 1
		y1 := y0 + m.queueInnerHeight() - 1
		if y <= y0 {
			m.qOffset = max(0, m.qOffset-1)
		}
		if y >= y1 {
			m.qOffset = min(m.maxQueueOffset(), m.qOffset+1)
		}
		return
	}
	if pane == "output" {
		y0 := bodyStart + m.queueH + 1
		y1 := y0 + m.outputInnerHeight() - 1
		m.followOutput = false
		if y <= y0 {
			m.vp.LineUp(1)
		}
		if y >= y1 {
			m.vp.LineDown(1)
		}
	}
}

func isLeftPress(mouse string) bool {
	m := strings.ToLower(mouse)
	return (strings.Contains(m, "left") || strings.Contains(m, "button1")) && (strings.Contains(m, "press") || strings.Contains(m, "down"))
}

func isLeftDrag(mouse string) bool {
	m := strings.ToLower(mouse)
	return (strings.Contains(m, "left") || strings.Contains(m, "button1")) && (strings.Contains(m, "drag") || strings.Contains(m, "motion"))
}

func isLeftRelease(mouse string) bool {
	m := strings.ToLower(mouse)
	return (strings.Contains(m, "left") || strings.Contains(m, "button1")) && (strings.Contains(m, "release") || strings.Contains(m, "up"))
}

func clampInt(v, minV, maxV int) int {
	if v < minV {
		return minV
	}
	if v > maxV {
		return maxV
	}
	return v
}

func (m *model) syncViewport() {
	if len(m.jobs) == 0 || m.selected < 0 || m.selected >= len(m.jobs) {
		m.outputLines = []string{"No output yet"}
		m.vp.SetContent("No output yet")
		m.vp.GotoTop()
		return
	}

	j := m.jobs[m.selected]
	content := strings.TrimSpace(j.Output.String())
	if content == "" {
		content = "No output for this job yet"
	}
	if j.Err != "" {
		content += "\n\nerror: " + j.Err
	}

	content = cleanRenderedOutput(content)

	content = wrapToWidth(content, m.outputInnerWidth())
	if content == "" {
		content = "No output for this job yet"
	}
	m.outputLines = strings.Split(content, "\n")

	previousOffset := m.vp.YOffset
	wasAtBottom := m.vp.AtBottom()
	m.vp.SetContent(strings.Join(m.outputLines, "\n"))

	if m.followOutput || wasAtBottom {
		m.vp.GotoBottom()
		return
	}

	maxOffset := max(0, m.vp.TotalLineCount()-m.vp.Height)
	if previousOffset > maxOffset {
		previousOffset = maxOffset
	}
	if previousOffset < 0 {
		previousOffset = 0
	}
	m.vp.SetYOffset(previousOffset)
}

func wrapToWidth(s string, width int) string {
	if width <= 1 || s == "" {
		return s
	}

	lines := strings.Split(s, "\n")
	wrapped := make([]string, 0, len(lines))

	for _, line := range lines {
		r := []rune(line)
		if len(r) == 0 {
			wrapped = append(wrapped, "")
			continue
		}

		for len(r) > width {
			wrapped = append(wrapped, string(r[:width]))
			r = r[width:]
		}
		wrapped = append(wrapped, string(r))
	}

	return strings.Join(wrapped, "\n")
}

func sanitizeOutputChunk(s string) string {
	clean := strings.ReplaceAll(s, "\x00", "")
	clean = strings.ReplaceAll(clean, "\r", "\n")
	clean = ansiSeqRE.ReplaceAllString(clean, "")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, clean)
}

func cleanRenderedOutput(s string) string {
	if s == "" {
		return s
	}

	s = internalBlockRE.ReplaceAllString(s, "")
	s = internalTokenRE.ReplaceAllString(s, "")
	s = internalLineRE.ReplaceAllString(s, "")
	s = internalPrintfLeakRE.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "__qmands_status", "")
	s = strings.ReplaceAll(s, "__qman", "")
	s = strings.ReplaceAll(s, "ds_status", "")

	lines := strings.Split(s, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" {
			kept = append(kept, "")
			continue
		}
		if internalNoiseRE.MatchString(line) {
			continue
		}
		if trim == "%" {
			continue
		}
		if strings.Contains(line, " qmands %") {
			continue
		}
		if trim == "p" {
			continue
		}
		if strings.HasPrefix(trim, "printf ") && strings.Contains(trim, "$?") {
			continue
		}
		if strings.Contains(line, "{ ") && strings.Contains(line, "; }") && strings.Contains(line, "printf") {
			continue
		}
		kept = append(kept, line)
	}

	for len(kept) > 0 && strings.TrimSpace(kept[0]) == "" {
		kept = kept[1:]
	}
	for len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
		kept = kept[:len(kept)-1]
	}

	if len(kept) == 0 {
		return ""
	}
	return strings.Join(kept, "\n")
}

func (m model) selectedJobOutput() string {
	if m.selected < 0 || m.selected >= len(m.jobs) {
		return ""
	}
	j := m.jobs[m.selected]
	content := strings.TrimSpace(cleanRenderedOutput(j.Output.String()))
	if j.Err != "" {
		if content != "" {
			content += "\n\n"
		}
		content += "error: " + j.Err
	}
	return content
}

func copyToClipboard(s string) error {
	cmd := exec.Command("pbcopy")
	cmd.Stdin = strings.NewReader(s)
	return cmd.Run()
}

func (m *model) findJob(id int) *job {
	for _, j := range m.jobs {
		if j.ID == id {
			return j
		}
	}
	return nil
}

func (m model) indexByID(id int) int {
	for i, j := range m.jobs {
		if j.ID == id {
			return i
		}
	}
	return 0
}

func (m model) selectedJobID() int {
	if m.selected < 0 || m.selected >= len(m.jobs) {
		return 0
	}
	return m.jobs[m.selected].ID
}

func truncate(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen-1]) + "…"
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
