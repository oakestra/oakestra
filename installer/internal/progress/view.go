package progress

import (
	"context"
	"time"

	"charm.land/bubbles/v2/progress"
	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/dustin/go-humanize"
)

const refreshInterval = 100 * time.Millisecond

type transferEndedMsg struct{}
type refreshMsg struct{}

type transferView struct {
	ctx        context.Context
	label      string
	totalBytes int64
	bytesRead  func() int64
	readDone   <-chan struct{}
	bar        progress.Model
	spinner    spinner.Model
	width      int
	done       bool
}

func newTransferView(ctx context.Context, label string, totalBytes int64, bytesRead func() int64, readDone <-chan struct{}) transferView {
	return transferView{
		ctx:        ctx,
		label:      label,
		totalBytes: totalBytes,
		bytesRead:  bytesRead,
		readDone:   readDone,
		bar:        progress.New(progress.WithoutPercentage()),
		spinner:    spinner.New(),
		width:      80,
	}
}

func (m transferView) Init() tea.Cmd {
	if m.totalBytes < 0 {
		return tea.Batch(m.waitForReadEnd, m.spinner.Tick)
	}
	return tea.Batch(m.waitForReadEnd, refreshProgress())
}

func (m transferView) waitForReadEnd() tea.Msg {
	select {
	case <-m.ctx.Done():
	case <-m.readDone:
	}
	return transferEndedMsg{}
}

func refreshProgress() tea.Cmd {
	return tea.Tick(refreshInterval, func(time.Time) tea.Msg { return refreshMsg{} })
}

func (m transferView) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case transferEndedMsg:
		m.done = true
		return m, tea.Quit
	case tea.WindowSizeMsg:
		if msg.Width > 0 {
			m.width = msg.Width
		}
	case refreshMsg:
		return m, refreshProgress()
	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m transferView) View() tea.View {
	if m.done {
		return tea.NewView("")
	}

	bytesRead := m.bytesRead()
	amount := humanize.IBytes(uint64(bytesRead))
	line := m.label + "  " + amount
	if m.totalBytes > 0 {
		line += " / " + humanize.IBytes(uint64(m.totalBytes))
		barWidth := min(24, m.width-lipgloss.Width(line)-2)
		if barWidth > 0 {
			m.bar.SetWidth(barWidth)
			fraction := min(1, float64(bytesRead)/float64(m.totalBytes))
			line += "  " + m.bar.ViewAs(fraction)
		}
	} else {
		line = m.spinner.View() + "  " + line
	}

	return tea.NewView(lipgloss.NewStyle().MaxWidth(m.width).Render(line))
}
