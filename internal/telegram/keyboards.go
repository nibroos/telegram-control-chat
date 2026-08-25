package telegram

import (
	"strings"
)

// Callback data prefixes. Callback data is client-supplied on the way back, so
// it carries opaque identifiers only — never a command, a path or an argument.
const (
	callbackApprove = "ap"
	callbackReject  = "rj"
	callbackSelect  = "pc"
	callbackNoop    = "no"
)

// approvalKeyboard renders the Approve/Reject buttons for one approval ID.
func approvalKeyboard(approvalID string) *InlineKeyboardMarkup {
	return &InlineKeyboardMarkup{
		InlineKeyboard: [][]InlineKeyboardButton{{
			{Text: "✅ Approve", CallbackData: callbackApprove + ":" + approvalID},
			{Text: "❌ Reject", CallbackData: callbackReject + ":" + approvalID},
		}},
	}
}

// agentKeyboard renders one button per paired PC.
func agentKeyboard(agents []agentButton) *InlineKeyboardMarkup {
	rows := make([][]InlineKeyboardButton, 0, len(agents))
	for _, a := range agents {
		marker := "🔴"
		if a.Online {
			marker = "🟢"
		}
		label := marker + " " + a.Name
		if a.Selected {
			label += "  ·  current"
		}
		rows = append(rows, []InlineKeyboardButton{{
			Text:         label,
			CallbackData: callbackSelect + ":" + a.ID,
		}})
	}
	return &InlineKeyboardMarkup{InlineKeyboard: rows}
}

// agentButton is the display state of one PC in the selection keyboard.
type agentButton struct {
	ID       string
	Name     string
	Online   bool
	Selected bool
}

// parseCallback splits callback data into its action and its identifier.
func parseCallback(data string) (action, id string, ok bool) {
	action, id, found := strings.Cut(data, ":")
	if !found || action == "" || id == "" {
		return "", "", false
	}
	return action, id, true
}
