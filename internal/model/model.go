package model

import (
	"context"
	"fmt"
	"os"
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
}

var ansiSeqRE = regexp.MustCompile("\\x1b\\[[0-?]*[ -/]*[@-~]|\\x1b\\][^\\a]*(?:\\a|\\x1b\\\\)|\\x1b[@-_]")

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
		case "pgup":
			handled = true
			m.qOffset = max(0, m.qOffset-m.queueInnerHeight())
		case "pgdown":
			handled = true
			m.qOffset = min(m.maxQueueOffset(), m.qOffset+m.queueInnerHeight())
		case "ctrl+up":
			handled = true
			m.followOutput = false
			m.vp.LineUp(1)
		case "ctrl+down":
			handled = true
			m.followOutput = false
			m.vp.LineDown(1)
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
		case "tab":
			handled = true
			if m.currentMode == runner.ModeShared {
				m.currentMode = runner.ModeIsolated
			} else {
				m.currentMode = runner.ModeShared
			}
			m.status = fmt.Sprintf("Next command mode: %s", m.currentMode)
		}

		if !handled {
			var icmd tea.Cmd
			m.input, icmd = m.input.Update(msg)
			cmds = append(cmds, icmd)
		}

	case tea.MouseMsg:
		m.followOutput = false
		var vpcmd tea.Cmd
		m.vp, vpcmd = m.vp.Update(msg)
		cmds = append(cmds, vpcmd)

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
	outputPane := lipgloss.NewStyle().Width(m.outputInnerWidth()).Height(m.outputInnerHeight()).Border(lipgloss.RoundedBorder()).Render(m.vp.View())

	modeBadge := lipgloss.NewStyle().Foreground(lipgloss.Color("230")).Background(lipgloss.Color("31")).Padding(0, 1).Render(strings.ToUpper(string(m.currentMode)))
	statusColor := lipgloss.Color("250")
	if m.runningID != 0 {
		statusColor = lipgloss.Color("81")
	}
	if m.err != "" {
		statusColor = lipgloss.Color("203")
	}
	status := lipgloss.NewStyle().Foreground(statusColor).Render(truncate(m.status, max(12, m.width-20)))

	helpText := "Enter queue | Tab mode | up/down select | PgUp/PgDn queue | wheel/Ctrl+up/down/Home/End output | Ctrl+D delete pending | Ctrl+R retry | Ctrl+C cancel/quit | Ctrl+Q quit"
	help := lipgloss.NewStyle().Foreground(lipgloss.Color("245")).Render(truncate(helpText, max(12, m.width)))

	inputBar := lipgloss.NewStyle().Border(lipgloss.NormalBorder(), true, false, false, false).Padding(0, 1).Render(m.input.View())

	body := queuePane
	if m.stacked {
		body = lipgloss.JoinVertical(lipgloss.Left, queuePane, outputPane)
	} else {
		body = lipgloss.JoinHorizontal(lipgloss.Top, queuePane, " ", outputPane)
	}
	return lipgloss.JoinVertical(lipgloss.Left,
		header,
		sub,
		lipgloss.JoinHorizontal(lipgloss.Top, modeBadge, " ", status),
		body,
		inputBar,
		help,
	)
}

func (m model) renderQueueWindow(maxWidth int) string {
	rows := m.queueRows(maxWidth)
	height := m.queueInnerHeight()
	start := min(m.qOffset, max(0, len(rows)-height))
	end := min(len(rows), start+height)

	visible := rows[start:end]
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
		style := lipgloss.NewStyle().Foreground(colorForStatus(j.Status))
		if i == m.selected {
			style = style.Bold(true)
		}
		rows = append(rows, style.Render(line))
	}
	return rows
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

	m.stacked = m.width < 90
	if m.stacked {
		m.queueW = m.width
		m.outputW = m.width
		m.queueH = max(5, bodyHeight/3)
		m.outputH = max(4, bodyHeight-m.queueH)
	} else {
		m.queueW = m.width / 3
		if m.queueW < 34 {
			m.queueW = 34
		}
		if m.queueW > 52 {
			m.queueW = 52
		}
		if m.queueW > m.width-36 {
			m.queueW = m.width - 36
		}
		m.outputW = max(30, m.width-m.queueW-1)
		m.queueH = bodyHeight
		m.outputH = bodyHeight
	}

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

func lineCount(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

func (m *model) syncViewport() {
	if len(m.jobs) == 0 || m.selected < 0 || m.selected >= len(m.jobs) {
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

	content = wrapToWidth(content, m.outputInnerWidth())

	previousOffset := m.vp.YOffset
	wasAtBottom := m.vp.AtBottom()
	m.vp.SetContent(content)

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
	clean := strings.ReplaceAll(s, "\r", "")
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

func colorForStatus(s jobStatus) lipgloss.Color {
	switch s {
	case statusRunning:
		return lipgloss.Color("81")
	case statusDone:
		return lipgloss.Color("42")
	case statusFailed:
		return lipgloss.Color("203")
	case statusCanceled:
		return lipgloss.Color("214")
	default:
		return lipgloss.Color("252")
	}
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
