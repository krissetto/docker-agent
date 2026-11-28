package dialog

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/messages"
	"github.com/docker/docker-agent/pkg/tui/components/scrollview"
	"github.com/docker/docker-agent/pkg/tui/components/tool"
	"github.com/docker/docker-agent/pkg/tui/components/toolconfirm"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	tuimessages "github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/tui/types"
)

const toolConfirmDialogWidthPercent = 70

// ConfirmationSessionState is the session-state surface the confirmation
// dialog needs: the message list's surface for rendering the tool call, plus
// the session-wide approval flip for the "all tools" decision.
type ConfirmationSessionState interface {
	messages.SessionState
	SetYoloMode(yoloMode bool)
}

var (
	_ ConfirmationSessionState = (*service.SessionState)(nil)
	_ ConfirmationSessionState = (*service.EmbeddedSessionState)(nil)
)

type toolConfirmationDialog struct {
	BaseDialog

	msg               *runtime.ToolCallConfirmationEvent
	keyMap            toolconfirm.KeyMap
	sessionState      ConfirmationSessionState
	permissionPattern string // cached permission pattern for this tool call
	choicesStart      int
	choiceScroll      *scrollview.Model
	choiceHeight      int
	decisionQuestion  bool
	// toolView is the registered renderer's preview for this call, if the
	// application registered one; otherwise the static text preview is used.
	toolView layout.Model
}

func (d *toolConfirmationDialog) dialogDimensions() (dialogWidth, contentWidth int) {
	dialogWidth = d.ComputeDialogWidth(toolConfirmDialogWidthPercent, 36, 120)
	contentWidth = max(1, dialogWidth-styles.DialogStyle.GetHorizontalFrameSize())
	return dialogWidth, contentWidth
}

func (d *toolConfirmationDialog) SetSize(width, height int) tea.Cmd {
	d.BaseDialog.SetSize(width, height)
	d.prepareLayout()
	if d.ActionsFocused() {
		d.revealChoice()
	}
	return nil
}

func (d *toolConfirmationDialog) options() []Action {
	if d.msg.SingleUseApproval() {
		return []Action{
			{Label: "No", Key: tea.KeyPressMsg{Code: 'N', Text: "N"}, Default: true, HideShortcut: true},
			{Label: "Yes, once", Key: tea.KeyPressMsg{Code: 'Y', Text: "Y"}},
		}
	}
	return []Action{
		{Label: "No", Key: tea.KeyPressMsg{Code: 'N', Text: "N"}, Default: true, HideShortcut: true},
		{Label: "Yes, once", Key: tea.KeyPressMsg{Code: 'Y', Text: "Y"}},
		{Label: "Always allow tool", Key: tea.KeyPressMsg{Code: 'T', Text: "T"}},
		{Label: "Balanced mode", Key: tea.KeyPressMsg{Code: 'B', Text: "B"}},
		{Label: "Allow all tools", Key: tea.KeyPressMsg{Code: 'A', Text: "A"}},
		{Label: "Reject with reason", Key: tea.KeyPressMsg{Code: 'R', Text: "R"}},
	}
}

func (d *toolConfirmationDialog) renderOptions(contentWidth int) string {
	if d.choiceScroll != nil {
		contentWidth = d.choiceScroll.ContentWidth()
	}
	width := max(1, contentWidth)
	indent := min(2, width-1)
	d.actions = d.options()
	d.actionRows = nil
	d.actionLines = make([]int, len(d.actions))
	labelWidth := 0
	for _, action := range d.actions {
		labelWidth = max(labelWidth, lipgloss.Width(action.Label))
	}
	labelWidth = min(labelWidth, max(1, width-indent-5))
	selected := d.selectedAction(d.actions)
	var rendered []string
	for i, action := range d.actions {
		style := styles.NoStyle.Foreground(styles.TextPrimary)
		prefix := strings.Repeat(" ", indent)
		if i == selected {
			style = style.Foreground(styles.SelectedFg).Background(styles.Selected).Bold(true)
			if indent > 0 {
				prefix = "›" + strings.Repeat(" ", indent-1)
			}
		}
		label := ansi.Truncate(action.Label, labelWidth, "…")
		if shortcut := action.shortcut(); shortcut != "" {
			label += strings.Repeat(" ", labelWidth-lipgloss.Width(label)+2) + "[" + shortcut + "]"
		}
		text := ansi.Truncate(prefix+label, width, "")
		text += strings.Repeat(" ", max(0, width-lipgloss.Width(text)))
		d.actionLines[i] = len(d.actionRows)
		d.actionRows = append(d.actionRows, dialogActionRow{
			text: text,
			hits: []dialogActionHit{{width: width, key: action.Key}},
		})
		rendered = append(rendered, style.Render(text))
	}
	return strings.Join(rendered, "\n")
}

// safetyConventionKeys group a blast-radius assessment into a readable warning.
// Without blast_radius, generic reason/category fields remain hook annotations.
var safetyConventionKeys = map[string]struct{}{
	"blast_radius": {},
	"category":     {},
	"reason":       {},
	"safety_label": {},
}

// blastRadiusBadge maps the assessment's blast_radius vocabulary onto theme colors.
// Unknown values render unstyled so the
// renderer never silently drops data it doesn't recognise.
func blastRadiusBadge(value string) string {
	style := styles.BaseStyle.Bold(true)
	switch value {
	case "safe":
		style = style.Foreground(styles.Success)
	case "low":
		style = style.Foreground(styles.Success)
	case "medium":
		style = style.Foreground(styles.Warning)
	case "high":
		style = style.Foreground(styles.Error)
	case "unknown":
		style = style.Foreground(styles.TextMuted)
	default:
		return value
	}
	return style.Render(value)
}

// renderSafetyWarning describes the supplied assessment; classification is not authorization.
// Native tool labeling and hook metadata may contribute these fields.
func (d *toolConfirmationDialog) renderSafetyWarning(contentWidth int) string {
	radius, ok := d.msg.Metadata["blast_radius"]
	if !ok {
		switch d.msg.Metadata["safety_label"] {
		case "safe":
			return styles.DialogContentStyle.Foreground(styles.Success).Width(contentWidth).Render("Safety assessment: recognized read-only.")
		case "destructive":
			return styles.DialogContentStyle.Foreground(styles.Warning).Width(contentWidth).Render("Safety assessment: recognized destructive.")
		default:
			return ""
		}
	}

	var heading string
	switch radius {
	case "safe":
		heading = styles.BaseStyle.Bold(true).Foreground(styles.Success).
			Render("✓ Read-only command — " + blastRadiusBadge(radius))
	case "unknown":
		// Not positively recognised ≠ destructive: crying wolf on every
		// unlisted command would teach users to ignore the real warnings.
		heading = styles.BaseStyle.Bold(true).Foreground(styles.Warning).
			Render("⚠  Unrecognised command — not classified as safe")
	default:
		heading = styles.BaseStyle.Bold(true).Foreground(styles.Warning).
			Render(fmt.Sprintf("⚠  Destructive command — %s blast radius", blastRadiusBadge(radius)))
	}

	lines := []string{heading}
	if reason := d.msg.Metadata["reason"]; reason != "" {
		lines = append(lines, "  "+styles.DialogContentStyle.Render(reason))
	}

	return styles.DialogContentStyle.Width(contentWidth).Render(
		lipgloss.JoinVertical(lipgloss.Left, lines...),
	)
}

// renderMetadata renders the key/value annotations attached to the
// confirmation prompt (static toolset metadata merged with any
// permission_request / preempt-yolo pre_tool_use hook contributions). Returns ""
// when there is none.
//
// Assessment fields (see [safetyConventionKeys]) are rendered by
// [renderSafetyWarning] as a readable warning block instead of as
// raw key/value rows. Anything else renders as plain text so a
// permission_request hook's freeform annotations still surface.
func (d *toolConfirmationDialog) renderMetadata(contentWidth int) string {
	if len(d.msg.Metadata) == 0 {
		return ""
	}

	// Only suppress convention keys when blast_radius is present —
	// then renderSafetyWarning is composing the message from them.
	// Otherwise (no safety verdict in play), keys like `reason` and
	// `category` are just regular permission_request metadata and
	// should render as plain pairs.
	_, hasBlastRadius := d.msg.Metadata["blast_radius"]

	var lines []string
	for _, k := range slices.Sorted(maps.Keys(d.msg.Metadata)) {
		if k == "safety_label" {
			switch strings.ToLower(strings.TrimSpace(d.msg.Metadata[k])) {
			case "", "unknown", "safe", "destructive":
				continue
			}
		}
		if hasBlastRadius {
			if _, ok := safetyConventionKeys[k]; ok {
				continue
			}
		}
		key := styles.MutedStyle.Render(k + ": ")
		val := styles.DialogContentStyle.Render(d.msg.Metadata[k])
		lines = append(lines, fmt.Sprintf("  %s%s", key, val))
	}
	if len(lines) == 0 {
		return ""
	}

	header := styles.SecondaryStyle.Render("Metadata")
	lines = append([]string{header}, lines...)
	return styles.DialogContentStyle.Width(contentWidth).Render(
		lipgloss.JoinVertical(lipgloss.Left, lines...),
	)
}

// NewToolConfirmationDialog creates a new tool confirmation dialog. An optional
// registry supplies the application's custom tool renderers for the preview.
func NewToolConfirmationDialog(ar *animation.Runtime, msg *runtime.ToolCallConfirmationEvent, sessionState ConfirmationSessionState, registries ...*tool.Registry) Dialog {
	// Cache the permission pattern for the tool-specific approval.
	pattern := toolconfirm.BuildPermissionPattern(msg.ToolCall)

	d := &toolConfirmationDialog{
		msg:               msg,
		sessionState:      sessionState,
		keyMap:            toolconfirm.DefaultKeyMap(),
		permissionPattern: pattern,
	}
	if len(registries) > 0 && registries[0] != nil {
		call := types.ToolCallMessage(msg.AgentName, msg.ToolCall, msg.ToolDefinition, types.ToolStatusPending)
		d.toolView = registries[0].CustomView(ar, call, sessionState)
	}
	return d
}

// renderPreview shows the registered renderer's view when one applies, and the
// static argument summary otherwise.
func (d *toolConfirmationDialog) renderPreview(width int) string {
	if d.toolView != nil {
		d.toolView.SetSize(width, 0)
		return d.toolView.View()
	}
	return toolconfirm.Preview(d.msg.ToolCall, d.msg.ToolDefinition, width)
}

// Init initializes the tool confirmation dialog
func (d *toolConfirmationDialog) Init() tea.Cmd { return nil }

// InteractionIdentity identifies the runtime decision answered by this dialog.
func (d *toolConfirmationDialog) InteractionIdentity() (sessionID, requestID string) {
	return d.msg.SessionID, d.msg.RequestID
}

func (d *toolConfirmationDialog) response(request runtime.ResumeRequest) tuimessages.InteractionResponseMsg {
	return tuimessages.InteractionResponseMsg{
		SessionID: d.msg.SessionID,
		Response: runtime.InteractionResponse{
			InteractionID: d.msg.RequestID,
			Kind:          runtime.InteractionConfirmation,
			Resume:        request,
		},
	}
}

// closeCmd closes this confirmation by instance. A bare CloseDialogMsg would
// close whatever is on top when it is delivered, which can be a newer
// confirmation that opened after this one was answered.
func (d *toolConfirmationDialog) closeCmd() tea.Cmd {
	return core.CmdHandler(CloseDialogByModelMsg{Model: d})
}

// OutsideClickDismissCmd keeps this mandatory decision open on outside clicks.
func (d *toolConfirmationDialog) OutsideClickDismissCmd() tea.Cmd { return nil }

// CancelDialogCmd implements SemanticCloser for every non-affirmative shared
// dismissal path (outside click, close control, Escape, and Ctrl-C).
func (d *toolConfirmationDialog) CancelDialogCmd() tea.Cmd {
	if !d.claimResponse() {
		return nil
	}
	return tea.Sequence(
		d.closeCmd(),
		core.CmdHandler(d.response(toolconfirm.Reject.Resume("", ""))),
	)
}

// executeAction dispatches a confirmation decision.
func (d *toolConfirmationDialog) executeAction(decision toolconfirm.Decision) (layout.Model, tea.Cmd) {
	if d.msg.SingleUseApproval() && decision != toolconfirm.Approve && decision != toolconfirm.Reject {
		return d, nil
	}
	if decision == toolconfirm.Reject {
		cmd := d.CancelDialogCmd()
		return d, cmd
	}
	if !d.claimResponse() {
		return d, nil
	}
	switch decision {
	case toolconfirm.Approve:
		return d, tea.Sequence(
			d.closeCmd(),
			core.CmdHandler(d.response(toolconfirm.Approve.Resume("", ""))),
		)
	case toolconfirm.ApproveTool:
		return d, tea.Sequence(
			d.closeCmd(),
			core.CmdHandler(d.response(toolconfirm.ApproveTool.Resume(d.permissionPattern, ""))),
		)
	case toolconfirm.ApproveBalanced:
		// A preempt/custom hook can raise a confirmation while the session
		// is autonomous. Balanced moves the runtime session off autonomous,
		// so the cached TUI flag must drop too — otherwise the sidebar keeps
		// claiming YOLO and Ctrl+Y "toggles" it straight back to autonomous.
		// Mirrors ApproveSession setting it true below.
		d.sessionState.SetYoloMode(false)
		return d, tea.Sequence(
			d.closeCmd(),
			core.CmdHandler(d.response(toolconfirm.ApproveBalanced.Resume("", ""))),
		)
	case toolconfirm.ApproveSession:
		d.sessionState.SetYoloMode(true)
		return d, tea.Sequence(
			d.closeCmd(),
			core.CmdHandler(d.response(toolconfirm.ApproveSession.Resume("", ""))),
		)
	}
	return d, nil
}

// Update handles messages for the tool confirmation dialog
func (d *toolConfirmationDialog) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	revealSelection := false
	switch msg.(type) {
	case tea.KeyPressMsg, tea.MouseClickMsg:
		defer func() {
			d.prepareLayout()
			if revealSelection {
				d.revealChoice()
			}
		}()
	}
	if d.choiceScroll != nil && d.inChoiceRegion(msg) {
		if handled, cmd := d.choiceScroll.Update(msg); handled {
			return d, cmd
		}
	}
	if d.outsideScrollRegions(msg) {
		return d, nil
	}
	if handled, cmd := d.UpdateBodyScroll(msg); handled {
		return d, cmd
	}
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		cmd := d.SetSize(msg.Width, msg.Height)
		return d, cmd

	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			return d.handleMouseClick(msg)
		}
		return d, nil

	case tea.KeyPressMsg:
		if !d.ActionsFocused() {
			switch msg.Code {
			case tea.KeyLeft, tea.KeyRight, tea.KeyUp, tea.KeyDown, tea.KeyEnter:
				d.FocusDefaultAction()
			}
		}
		if action, handled := d.HandleActionKey(msg); handled {
			if action.Code == 0 {
				revealSelection = d.ActionsFocused()
				return d, nil
			}
			msg = action
		}
		if cmd := HandleQuit(msg); cmd != nil || msg.Code == tea.KeyEscape {
			cmd := d.CancelDialogCmd()
			return d, cmd
		}

		if !d.msg.SingleUseApproval() && (msg.String() == "r" || msg.String() == "R") && !d.responseSent {
			d.FocusDefaultAction()
			d.BlurActions()
			revealSelection = true
			return d, core.CmdHandler(OpenDialogMsg{Model: NewToolRejectionReasonDialog(d.msg.SessionID, d.msg.RequestID)})
		}

		if decision, ok := d.keyMap.DecisionFor(msg); ok {
			return d.executeAction(decision)
		}
	}

	return d, nil
}

func (d *toolConfirmationDialog) outsideScrollRegions(msg tea.Msg) bool {
	var x, y int
	switch m := msg.(type) {
	case tea.MouseWheelMsg:
		x, y = m.X, m.Y
	case tuimessages.WheelCoalescedMsg:
		x, y = m.X, m.Y
	default:
		return false
	}
	return x < d.bodyX || x >= d.bodyX+d.bodyWidth || y < d.bodyY || y >= d.bodyY+d.bodyHeight
}

func (d *toolConfirmationDialog) inChoiceRegion(msg tea.Msg) bool {
	var x, y int
	switch m := msg.(type) {
	case tea.MouseWheelMsg:
		x, y = m.X, m.Y
	case tuimessages.WheelCoalescedMsg:
		x, y = m.X, m.Y
	case tea.MouseClickMsg:
		x, y = m.X, m.Y
	case tea.MouseMotionMsg:
		x, y = m.X, m.Y
	case tea.MouseReleaseMsg:
		x, y = m.X, m.Y
	default:
		return false
	}
	return x >= d.bodyX && x < d.bodyX+d.bodyWidth && y >= d.choicesStart && y < d.choicesStart+d.choiceHeight
}

func (d *toolConfirmationDialog) handleMouseClick(msg tea.MouseClickMsg) (layout.Model, tea.Cmd) {
	view := d.View()
	row, col := d.CenterDialog(view)
	dl := NewDialogLayout(view, row, col)
	if d.CloseButtonHit(msg, dl) {
		cmd := d.CancelDialogCmd()
		return d, cmd
	}
	if action, ok := d.ActionKeyAt(msg.X, msg.Y, dl); ok {
		d.BlurActions()
		return d.Update(action)
	}
	return d, nil
}

func (d *toolConfirmationDialog) content() (style lipgloss.Style, width int, header, body, footer string) {
	dialogWidth, contentWidth := d.dialogDimensions()
	bodyWidth := d.BodyContentWidth(dialogWidth)
	header = RenderDialogHeader(toolconfirm.Title, contentWidth, styles.DialogTitleStyle)
	footer = d.renderDecisions(contentWidth)
	var parts []string
	if d.msg.SingleUseApproval() {
		parts = append(parts, styles.SecondaryStyle.Render(d.msg.ApprovalTitle()))
	}
	if arguments := d.renderPreview(bodyWidth); arguments != "" {
		parts = append(parts, arguments)
	}
	if warning := d.renderSafetyWarning(bodyWidth); warning != "" {
		if len(parts) > 0 {
			parts = append(parts, "")
		}
		parts = append(parts, warning)
	}
	if metadata := d.renderMetadata(bodyWidth); metadata != "" {
		if len(parts) > 0 {
			parts = append(parts, "")
		}
		parts = append(parts, metadata)
	}

	return styles.DialogStyle, dialogWidth, header, lipgloss.JoinVertical(lipgloss.Left, parts...), footer
}

func (d *toolConfirmationDialog) View() string {
	style, width, header, body, footer := d.content()
	return d.RenderScrollableBody(style, width, header, body, footer)
}

func (d *toolConfirmationDialog) prepareLayout() {
	width, inner := d.dialogDimensions()
	style, _, _, available := d.bodyFrame(styles.DialogStyle, width)
	if d.choiceScroll == nil {
		d.choiceScroll = d.newScrollview(scrollview.WithKeyMap(nil), scrollview.WithFadeEffectDisabled(), scrollview.WithReserveScrollbarSpace(true))
	}
	d.choiceScroll.SetSize(inner, max(1, d.choiceHeight))
	options := d.renderOptions(inner)
	d.decisionQuestion = available >= 14
	questionRows := 0
	if d.decisionQuestion {
		questionRows = 2
	}
	d.choiceHeight = min(lipgloss.Height(options), max(1, available-1-questionRows))
	d.choiceScroll.SetSize(inner, d.choiceHeight)
	d.choiceScroll.SetContent(strings.Split(options, "\n"), lipgloss.Height(options))
	if d.bodyScroll == nil {
		d.bodyScroll = d.newScrollview(scrollview.WithKeyMap(nil), scrollview.WithReserveScrollbarSpace(true))
	}
	_, _, header, body, footer := d.content()
	d.PrepareScrollableBody(style, width, header, body, footer)
	d.choicesStart = d.bodyY + d.bodyHeight + d.bodyFooterGap + questionRows
	d.choiceScroll.SetPosition(d.bodyX, d.choicesStart)
	d.revealChoice()
}

func (d *toolConfirmationDialog) renderDecisions(width int) string {
	options := d.renderOptions(width)
	if d.choiceScroll != nil {
		lines := strings.Split(options, "\n")
		options = d.choiceScroll.ViewWithRestyledLines(lines[min(len(lines), d.choiceScroll.ScrollOffset()):])
	}
	var parts []string
	if d.decisionQuestion {
		parts = append(parts, styles.DialogQuestionStyle.Render(toolconfirm.Question), "")
	}
	parts = append(parts, options)
	return strings.Join(parts, "\n")
}

func (d *toolConfirmationDialog) ActionKeyAt(x, y int, dl DialogLayout) (tea.KeyPressMsg, bool) {
	if d.choiceScroll == nil || x < d.bodyX || x >= d.bodyX+d.choiceScroll.ContentWidth() || y < d.choicesStart || y >= d.choicesStart+d.choiceHeight || y < dl.Row || y >= dl.Row+dl.Height {
		return tea.KeyPressMsg{}, false
	}
	row := y - d.choicesStart + d.choiceScroll.ScrollOffset()
	if row >= 0 && row < len(d.actionRows) {
		for _, hit := range d.actionRows[row].hits {
			if x-d.bodyX >= hit.x && x-d.bodyX < hit.x+hit.width {
				return hit.key, true
			}
		}
	}
	return tea.KeyPressMsg{}, false
}

func (d *toolConfirmationDialog) revealChoice() {
	selected := d.selectedAction(d.actions)
	if d.choiceScroll != nil && selected >= 0 && selected < len(d.actionLines) {
		d.choiceScroll.EnsureLineVisible(d.actionLines[selected])
	}
}

func (d *toolConfirmationDialog) Position() (row, col int) {
	return d.CenterDialog(d.View())
}

// DialogClosable allows explicit dismissal through the correlated rejection path.
func (d *toolConfirmationDialog) DialogClosable() bool { return true }

// StopAnimations has no work: proposed-call previews never own execution animations.
func (d *toolConfirmationDialog) StopAnimations() { d.BaseDialog.StopAnimations() }

func (d *toolConfirmationDialog) Cleanup() {}
