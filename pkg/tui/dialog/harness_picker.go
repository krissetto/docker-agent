package dialog

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/tui/widgets/textinput"
)

const harnessRowHeight = 2

// HarnessPickerConfig describes the active session's harness choices.
type HarnessPickerConfig struct {
	Options      []service.HarnessOption
	Selected     string
	CurrentAgent string
	WorkingDir   string
	// PickDirectory is false for remote sources, whose paths are opaque.
	PickDirectory bool
	// CanSwitch is false for attached child views and runtimes without switching.
	CanSwitch bool
	// ReadOnly views can open new tabs but never mutate their own session tree.
	ReadOnly bool
}

type harnessPickerDialog struct {
	BaseDialog
	cfg      HarnessPickerConfig
	selected int
	task     *textinput.Model
}

// NewHarnessPickerDialog lists the session source's harnesses and the ways to
// open one: a new tab here or in another workspace, switching this
// conversation, or spawning an allowed child with a task.
func NewHarnessPickerDialog(cfg HarnessPickerConfig) Dialog {
	d := &harnessPickerDialog{cfg: cfg}
	for i, o := range cfg.Options {
		if o.Agent.Name == cfg.Selected || slices.Contains(o.Aliases(), cfg.Selected) {
			d.selected = i
			break
		}
	}
	return d
}

func (d *harnessPickerDialog) Init() tea.Cmd            { return nil }
func (d *harnessPickerDialog) Position() (row, col int) { return d.CenterDialog(d.View()) }
func (d *harnessPickerDialog) View() string             { return d.render(false) }

func (d *harnessPickerDialog) SetSize(width, height int) tea.Cmd {
	cmd := d.BaseDialog.SetSize(width, height)
	d.render(true)
	d.revealSelection()
	return cmd
}

// CancelDialogCmd makes Esc and the close control step back from task entry.
func (d *harnessPickerDialog) CancelDialogCmd() tea.Cmd {
	if d.task != nil {
		return core.CmdHandler(harnessTaskBackMsg{})
	}
	return closeDialogCmd()
}

type harnessTaskBackMsg struct{}

func (d *harnessPickerDialog) option() (service.HarnessOption, bool) {
	if d.selected < 0 || d.selected >= len(d.cfg.Options) {
		return service.HarnessOption{}, false
	}
	return d.cfg.Options[d.selected], true
}

func (d *harnessPickerDialog) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	if preparesDialogBody(msg) {
		defer d.render(true)
	}
	if _, ok := msg.(harnessTaskBackMsg); ok {
		d.task = nil
		d.BlurActions()
		return d, nil
	}
	if k, ok := msg.(tea.KeyPressMsg); ok {
		if action, handled := d.HandleActionKey(k); handled {
			if action.Code == 0 {
				return d, nil
			}
			msg = action
		}
	}
	if d.task != nil {
		return d.updateTask(msg)
	}
	switch m := msg.(type) {
	case tea.WindowSizeMsg:
		return d, d.SetSize(m.Width, m.Height)
	case tea.MouseWheelMsg, tea.MouseMotionMsg, tea.MouseReleaseMsg, messages.WheelCoalescedMsg:
		if handled, cmd := d.UpdateBodyScroll(msg); handled {
			return d, cmd
		}
	case tea.MouseClickMsg:
		if m.Button == tea.MouseLeft {
			x, y, w, h := d.BodyScrollBounds()
			if m.X >= x && m.X < x+w && m.Y >= y && m.Y < y+h {
				if index := (m.Y - y + d.BodyScrollOffset()) / harnessRowHeight; index < len(d.cfg.Options) {
					d.selected = index
				}
			}
		}
	case tea.KeyPressMsg:
		if cmd := HandleQuit(m); cmd != nil {
			return d, cmd
		}
		last := len(d.cfg.Options) - 1
		switch m.String() {
		case "esc", "q":
			return d, closeDialogCmd()
		case "up", "k", "ctrl+p":
			d.selected = max(0, d.selected-1)
		case "down", "j", "ctrl+n":
			d.selected = max(0, min(last, d.selected+1))
		case "home", "g":
			d.selected = 0
		case "end", "G":
			d.selected = max(0, last)
		case "enter", "w", "s", "c":
			return d, d.activate(m.String())
		}
		d.revealSelection()
	}
	return d, nil
}

func (d *harnessPickerDialog) updateTask(msg tea.Msg) (layout.Model, tea.Cmd) {
	switch m := msg.(type) {
	case tea.WindowSizeMsg:
		return d, d.SetSize(m.Width, m.Height)
	case tea.KeyPressMsg:
		if cmd := HandleQuit(m); cmd != nil {
			return d, cmd
		}
		switch m.String() {
		case "esc":
			d.task = nil
			return d, nil
		case "enter":
			option, ok := d.option()
			if !ok {
				return d, nil
			}
			task := strings.TrimSpace(d.task.Value())
			return d, tea.Sequence(closeDialogCmd(), core.CmdHandler(messages.SpawnHarnessChildMsg{AgentName: option.Agent.Name, ChildName: option.ChildName, Task: task}))
		}
	}
	input, cmd := d.task.Update(msg)
	d.task = &input
	return d, cmd
}

// disabledReason explains an unavailable action; empty means available.
func (d *harnessPickerDialog) disabledReason(key string, option service.HarnessOption) string {
	switch key {
	case "w":
		if !d.cfg.PickDirectory {
			return "Remote workspaces: use /harness new " + option.Agent.Name + " <dir>"
		}
	case "s":
		switch {
		case d.cfg.ReadOnly:
			return "Read-only view: cannot switch agents"
		case option.Current:
			return "Already using " + option.Agent.Name
		case !d.cfg.CanSwitch:
			return "This view cannot switch agents"
		}
	case "c":
		if d.cfg.ReadOnly {
			return "Read-only view: cannot spawn children"
		}
		if option.ChildConflict {
			return fmt.Sprintf("%s's subagent name for %s is ambiguous", cmp.Or(d.cfg.CurrentAgent, "The current agent"), option.Agent.Name)
		}
		if !option.Child {
			return fmt.Sprintf("%s does not list %s as a subagent", cmp.Or(d.cfg.CurrentAgent, "The current agent"), option.Agent.Name)
		}
	}
	return ""
}

func (d *harnessPickerDialog) activate(key string) tea.Cmd {
	option, ok := d.option()
	if !ok || d.disabledReason(key, option) != "" {
		return nil
	}
	name := option.Agent.Name
	switch key {
	case "w":
		return tea.Sequence(closeDialogCmd(), core.CmdHandler(messages.PickHarnessWorkingDirMsg{AgentName: name}))
	case "s":
		return tea.Sequence(closeDialogCmd(), core.CmdHandler(messages.SwitchAgentMsg{AgentName: name}))
	case "c":
		input := textinput.New()
		input.SetStyles(styles.DialogInputStyle)
		input.Placeholder = "Task for " + name + " (optional)"
		input.CharLimit = 8000
		d.task = &input
		d.BlurActions()
		return d.task.Focus()
	default:
		return tea.Sequence(closeDialogCmd(), core.CmdHandler(messages.NewAgentSessionMsg{AgentName: name, WorkingDir: d.cfg.WorkingDir}))
	}
}

func (d *harnessPickerDialog) revealSelection() {
	if d.task == nil {
		line := d.selected * harnessRowHeight
		d.EnsureBodyLineVisible(line + harnessRowHeight - 1)
		d.EnsureBodyLineVisible(line)
	}
}

func (d *harnessPickerDialog) render(prepare bool) string {
	width := d.ComputeDialogWidth(70, 36, 100)
	inner := d.BodyContentWidth(width)
	header, body, footer := d.listContent(inner)
	if d.task != nil {
		header, body, footer = d.taskContent(inner)
	}
	if prepare {
		d.PrepareScrollableBody(styles.DialogStyle, width, header, body, footer)
		return ""
	}
	return d.RenderScrollableBody(styles.DialogStyle, width, header, body, footer)
}

func (d *harnessPickerDialog) listContent(inner int) (header, body, footer string) {
	header = RenderDialogHeader(fmt.Sprintf("Harnesses (%d)", len(d.cfg.Options)), inner, styles.DialogTitleStyle)
	option, ok := d.option()
	if !ok {
		body = styles.MutedStyle.Render(ansi.Hardwrap("No harnesses in this session's team. Add an agent with a harness: block to its config.", inner, true))
		actions := actionsForKeys("enter", "New tab")
		actions[0].Disabled = true
		return header, body, d.RenderActions(inner, actions...)
	}
	context := "Workspace: " + cmp.Or(d.cfg.WorkingDir, "default")
	for _, key := range []string{"c", "s", "w"} {
		if reason := d.disabledReason(key, option); reason != "" {
			context = reason
			break
		}
	}
	header += "\n" + styles.MutedStyle.Render(ansi.Truncate(context, inner, "…"))
	rows := make([]string, 0, len(d.cfg.Options))
	for i, o := range d.cfg.Options {
		rows = append(rows, d.renderRow(i, o, inner))
	}
	body = strings.Join(rows, "\n")
	actions := actionsForKeys("enter", "New tab", "w", "In workspace…", "s", "Switch", "c", "Spawn child…")
	for i, key := range []string{"enter", "w", "s", "c"} {
		actions[i].Disabled = d.disabledReason(key, option) != ""
	}
	return header, body, d.RenderActions(inner, actions...)
}

func (d *harnessPickerDialog) renderRow(index int, o service.HarnessOption, width int) string {
	selected := index == d.selected
	marker := "  "
	if selected {
		marker = "› "
	}
	name := styles.AgentAccentStyleFor(o.Agent.Name).Bold(true).Render(o.Agent.Name)
	meta := []string{o.Agent.Harness}
	if aliases := o.Aliases(); len(aliases) > 0 {
		meta = append(meta, "as "+strings.Join(aliases, ", "))
	}
	if o.Current {
		meta = append(meta, "current")
	}
	if o.Child {
		meta = append(meta, "child ok")
	}
	first := ansi.Truncate(marker+name+"  "+styles.MutedStyle.Render(strings.Join(meta, " · ")), width, "…")
	second := styles.MutedStyle.Render(ansi.Truncate("  "+strings.Join(strings.Fields(o.Agent.Description), " "), width, "…"))
	lines := []string{first, second}
	for i, line := range lines {
		lines[i] = line + strings.Repeat(" ", max(0, width-lipgloss.Width(line)))
		if selected {
			lines[i] = styles.NoStyle.Background(styles.Selected).Render(lines[i])
		}
	}
	return strings.Join(lines, "\n")
}

func (d *harnessPickerDialog) taskContent(inner int) (header, body, footer string) {
	option, _ := d.option()
	header = RenderDialogHeader("Spawn "+option.Agent.Name+" as a child", inner, styles.DialogTitleStyle)
	d.task.SetWidth(max(1, inner))
	hint := "Runs under this session in " + cmp.Or(d.cfg.WorkingDir, "its workspace") + " and opens its live view. Leave empty to start it idle."
	body = styles.MutedStyle.Render(ansi.Hardwrap(hint, inner, true)) + "\n\n" + d.task.View()
	return header, body, d.RenderActions(inner, actionsForKeys("enter", "Spawn child", "esc", "Back")...)
}
