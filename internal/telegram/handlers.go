package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"telegram-pc-ai/internal/agent"
	"telegram-pc-ai/internal/ai"
	"telegram-pc-ai/internal/audit"
	"telegram-pc-ai/internal/catalog"
	"telegram-pc-ai/internal/protocol"
	"telegram-pc-ai/internal/security"
	"telegram-pc-ai/internal/storage"
	"telegram-pc-ai/internal/telemetry"
	"telegram-pc-ai/internal/tools"
)

// handleCommand dispatches an explicit slash command.
func (b *Bot) handleCommand(ctx context.Context, msg *Message, text string) {
	chatID := msg.Chat.ID
	userID := msg.From.ID

	command, rest, _ := strings.Cut(text, " ")
	command = strings.ToLower(strings.TrimSpace(command))
	// A command sent in a group arrives as "/status@mybot".
	if at := strings.IndexByte(command, '@'); at > 0 {
		command = command[:at]
	}
	rest = strings.TrimSpace(rest)

	tx, ctx := b.tracer.StartTransaction(ctx, "telegram "+command, "request")
	tx.Label("command", command)
	tx.Label("user_id", userID)
	defer tx.End(telemetry.OutcomeSuccess)

	switch command {
	case "/start":
		b.cmdStart(ctx, chatID, msg.From)
	case "/help":
		b.cmdHelp(ctx, chatID)
	case "/status":
		b.cmdStatus(ctx, chatID, userID)
	case "/pc", "/pcs", "/agents":
		b.cmdListPCs(ctx, chatID, userID)
	case "/control", "/use":
		b.cmdControl(ctx, chatID, userID, rest)
	case "/pair":
		b.cmdPair(ctx, chatID, userID, rest)
	case "/screenshot":
		b.cmdScreenshot(ctx, chatID, userID)
	case "/approve":
		b.cmdDecide(ctx, chatID, userID, true)
	case "/reject":
		b.cmdDecide(ctx, chatID, userID, false)
	case "/jobs":
		b.cmdJobs(ctx, chatID, userID, rest)
	case "/cancel":
		// "/cancel 3" stops one background job; bare "/cancel" stops whatever
		// the current turn is doing.
		if rest != "" && b.cancelJob(ctx, chatID, userID, rest) {
			return
		}
		b.cmdCancel(ctx, chatID, userID)
	case "/clear":
		b.cmdClear(ctx, chatID, userID)
	case "/tools":
		b.cmdTools(ctx, chatID)
	default:
		b.reply(ctx, chatID, "I don't know that command. Send /help to see what I understand.")
	}
}

func (b *Bot) cmdStart(ctx context.Context, chatID int64, user *User) {
	name := user.FirstName
	if name == "" {
		name = "there"
	}
	b.replyHTML(ctx, chatID, fmt.Sprintf(
		"Hello %s.\n\nI can inspect and control your PC through a small set of audited tools. "+
			"Ask in plain language:\n\n"+
			"%s\n%s\n%s\n%s\n\n"+
			"Anything that changes your machine pauses for your approval first.\n\n"+
			"Send /help for the full command list, or /pc to see which computers are paired.",
		escapeHTML(name),
		code("what is using port 3000?"),
		code("show me what I changed in ~/projects/api"),
		code("run the tests in ~/projects/api"),
		code("take a screenshot"),
	))
}

func (b *Bot) cmdHelp(ctx context.Context, chatID int64) {
	b.replyHTML(ctx, chatID, strings.Join([]string{
		bold("Commands"),
		"",
		code("/status") + " — health of the PC you are controlling",
		code("/pc") + " — list paired computers and pick one",
		code("/control &lt;name&gt;") + " — switch to a specific PC",
		code("/pair &lt;code&gt;") + " — pair a new PC using the code it printed",
		code("/screenshot") + " — capture the screen now",
		code("/approve") + " · " + code("/reject") + " — answer the oldest pending request",
		code("/jobs") + " — background jobs; " + code("/jobs all") + " includes finished ones",
		code("/cancel") + " — stop the current turn, or " + code("/cancel 3") + " to stop a job",
		code("/clear") + " — forget this conversation and start fresh",
		code("/tools") + " — what I can do and what needs approval",
		"",
		bold("Anything else"),
		"",
		"Just describe what you want. I choose the tools, you approve anything that writes, deletes, runs or captures.",
	}, "\n"))
}

func (b *Bot) cmdTools(ctx context.Context, chatID int64) {
	byTier := map[catalog.Permission][]string{}
	for _, def := range b.perms.EnabledTools() {
		decision, err := b.perms.Decide(def.Name, json.RawMessage(`{}`))
		tier := def.Permission
		if err == nil {
			tier = decision.Permission
		}
		byTier[tier] = append(byTier[tier], def.Name)
	}
	var out []string
	out = append(out, bold("What I can do"), "")
	for _, tier := range []catalog.Permission{catalog.PermSafe, catalog.PermApproval, catalog.PermDangerous} {
		names := byTier[tier]
		if len(names) == 0 {
			continue
		}
		sort.Strings(names)
		switch tier {
		case catalog.PermSafe:
			out = append(out, bold("Runs immediately")+" (read-only)")
		case catalog.PermApproval:
			out = append(out, bold("Asks you first"))
		case catalog.PermDangerous:
			out = append(out, bold("Asks you first, and warns"))
		}
		out = append(out, code(strings.Join(names, ", ")), "")
	}
	b.replyHTML(ctx, chatID, strings.Join(out, "\n"))
}

// cmdStatus reports the health of the selected PC (specification section 29).
func (b *Bot) cmdStatus(ctx context.Context, chatID, userID int64) {
	record, err := b.selectedAgent(ctx, userID)
	if err != nil {
		b.reportNoAgent(ctx, chatID, err)
		return
	}
	if !b.hub.Online(record.ID) {
		b.replyHTML(ctx, chatID, offlineText(record))
		return
	}

	res, err := b.callTool(ctx, userID, record, catalog.SystemInfo, json.RawMessage(`{}`))
	if err != nil || res == nil || !res.Success {
		detail := "the PC did not answer"
		if res != nil && res.Error != nil {
			detail = res.Error.Message
		} else if err != nil {
			detail = err.Error()
		}
		b.replyHTML(ctx, chatID, "🟡 "+bold(record.Name)+" is connected but did not report its status.\n\n"+escapeHTML(detail))
		return
	}

	var info tools.SystemInfoResult
	if err := json.Unmarshal(res.Result, &info); err != nil {
		b.reply(ctx, chatID, "The PC returned a status I could not read.")
		return
	}
	conn, _ := b.hub.Get(record.ID)
	lines := []string{
		"🖥 " + bold("PC Status"),
		"",
		"Agent: 🟢 Online",
		"Hostname: " + escapeHTML(info.Hostname),
		"OS: " + escapeHTML(info.OS),
	}
	if info.CPUPercent > 0 {
		lines = append(lines, fmt.Sprintf("CPU: %.0f%% of %d cores", info.CPUPercent, info.CPUCount))
	}
	if info.MemoryTotal != "" {
		lines = append(lines, fmt.Sprintf("Memory: %.0f%% (%s of %s)", info.MemoryPct, info.MemoryUsed, info.MemoryTotal))
	}
	if info.DiskTotal != "" {
		lines = append(lines, fmt.Sprintf("Disk: %.0f%% (%s of %s)", info.DiskPct, info.DiskUsed, info.DiskTotal))
	}
	if info.Uptime != "" {
		lines = append(lines, "Uptime: "+escapeHTML(info.Uptime))
	}
	lines = append(lines, "")
	if conn != nil {
		lines = append(lines,
			"Agent connection: Healthy",
			"Connected since: "+conn.ConnectedAt.Local().Format("15:04:05"),
		)
	}
	b.replyHTML(ctx, chatID, strings.Join(lines, "\n"))
}

// cmdListPCs shows every paired computer (specification section 43).
func (b *Bot) cmdListPCs(ctx context.Context, chatID, userID int64) {
	agents, err := b.store.ListAgents(ctx)
	if err != nil {
		b.reply(ctx, chatID, "I could not read the list of paired computers.")
		return
	}
	if len(agents) == 0 {
		b.replyHTML(ctx, chatID, "No computers are paired yet.\n\n"+
			"Start the agent on the PC you want to control. It will print a six-digit code; send it here as "+
			code("/pair 123456")+".")
		return
	}
	selected := ""
	if user, err := b.store.GetUser(ctx, userID); err == nil {
		selected = user.SelectedAgentID
	}

	var buttons []agentButton
	var lines []string
	lines = append(lines, "🖥 "+bold("Paired computers"), "")
	for _, a := range agents {
		online := b.hub.Online(a.ID)
		buttons = append(buttons, agentButton{ID: a.ID, Name: a.Name, Online: online, Selected: a.ID == selected})
		marker := "🔴"
		detail := "offline"
		if online {
			marker = "🟢"
			detail = "online"
		} else if !a.LastSeenAt.IsZero() {
			detail = "last seen " + a.LastSeenAt.Local().Format("2006-01-02 15:04")
		}
		line := marker + " " + bold(a.Name) + " — " + detail
		if a.OS != "" {
			line += " · " + escapeHTML(a.OS)
		}
		if a.ID == selected {
			line += "  ← current"
		}
		lines = append(lines, line)
	}
	lines = append(lines, "", "Tap a computer to control it.")
	if _, err := b.api.SendMessage(ctx, chatID, strings.Join(lines, "\n"), &SendOptions{
		ParseMode: "HTML", ReplyMarkup: agentKeyboard(buttons),
	}); err != nil {
		b.log.Warn("cannot send PC list", "error", err)
	}
}

func (b *Bot) cmdControl(ctx context.Context, chatID, userID int64, name string) {
	if name == "" {
		b.replyHTML(ctx, chatID, "Which computer? Send "+code("/control DEV-PC")+" or use /pc to pick from a list.")
		return
	}
	record, err := b.store.GetAgentByName(ctx, name)
	if err != nil {
		b.reply(ctx, chatID, "I don't know a computer called "+name+". Send /pc to see what is paired.")
		return
	}
	b.selectAgent(ctx, chatID, userID, record)
}

func (b *Bot) selectAgent(ctx context.Context, chatID, userID int64, record *storage.Agent) {
	if err := b.store.SelectAgent(ctx, userID, record.ID); err != nil {
		b.reply(ctx, chatID, "I could not switch computers.")
		return
	}
	state := "🔴 offline"
	if b.hub.Online(record.ID) {
		state = "🟢 online"
	}
	b.replyHTML(ctx, chatID, "Now controlling "+bold(record.Name)+" ("+state+").")
}

// cmdPair completes an enrolment (specification sections 44 and 45).
func (b *Bot) cmdPair(ctx context.Context, chatID, userID int64, pairingCode string) {
	pairingCode = strings.TrimSpace(pairingCode)
	if pairingCode == "" {
		b.replyHTML(ctx, chatID, "Send the six-digit code the agent printed, for example "+code("/pair 847291")+".")
		return
	}
	// Brute-forcing a six-digit code is only prevented by capping attempts.
	if blocked, wait := b.pairing.Blocked(userID); blocked {
		b.reply(ctx, chatID, "Too many incorrect pairing codes. Try again in "+humanDuration(int(wait.Seconds())+1)+".")
		return
	}

	pairing, err := b.store.FindPendingPairingByCode(ctx, pairingCode)
	if err != nil {
		b.pairing.Fail(userID)
		b.audit.Record(ctx, audit.Event{UserID: userID, Event: "pairing_failed", Status: "denied"})
		b.reply(ctx, chatID, "That code is not valid or has expired. Restart the agent on the PC to get a new one.")
		return
	}

	token, err := security.GenerateToken()
	if err != nil {
		b.reply(ctx, chatID, "I could not generate credentials for that computer.")
		return
	}
	agentID := protocol.NewID("agent")
	record := &storage.Agent{
		ID: agentID, Name: pairing.Name, OS: pairing.OS, Arch: pairing.Arch,
		Hostname: pairing.Hostname, Version: pairing.Version, PairedBy: userID,
	}
	if err := b.store.CreateAgent(ctx, record, token); err != nil {
		b.log.Error("cannot create agent", "error", err)
		b.reply(ctx, chatID, "I could not save that computer. Is another PC already paired under the same name?")
		return
	}
	if err := b.store.ApprovePairing(ctx, pairing.ID, agentID, token); err != nil {
		b.log.Error("cannot approve pairing", "error", err)
		b.reply(ctx, chatID, "That pairing is no longer pending.")
		return
	}
	b.pairing.Reset(userID)
	b.audit.Record(ctx, audit.Event{
		UserID: userID, AgentID: agentID, Event: "pairing_approved", Status: "success",
	})
	if err := b.store.SelectAgent(ctx, userID, agentID); err != nil {
		b.log.Warn("cannot select newly paired agent", "error", err)
	}
	b.replyHTML(ctx, chatID, "✅ Paired.\n\nAgent: "+bold(pairing.Name)+"\nStatus: connecting…\n\n"+
		"It should come online within a few seconds. Send /status to check.")
}

// cmdScreenshot captures the screen without involving the model. The user
// asking for it directly is the approval; there is nothing for the AI to decide.
func (b *Bot) cmdScreenshot(ctx context.Context, chatID, userID int64) {
	record, err := b.selectedAgent(ctx, userID)
	if err != nil {
		b.reportNoAgent(ctx, chatID, err)
		return
	}
	if !b.hub.Online(record.ID) {
		b.replyHTML(ctx, chatID, offlineText(record))
		return
	}
	_ = b.api.SendChatAction(ctx, chatID, "upload_photo")

	res, err := b.callTool(ctx, userID, record, catalog.Screenshot, json.RawMessage(`{}`))
	if err != nil {
		b.reply(ctx, chatID, "I could not reach the PC: "+err.Error())
		return
	}
	if !res.Success || res.Binary == nil {
		message := "the agent returned no image"
		if res.Error != nil {
			message = res.Error.Message
		}
		b.replyHTML(ctx, chatID, "I could not capture the screen.\n\n"+escapeHTML(message))
		return
	}
	data, err := decodeBase64(res.Binary.DataB64)
	if err != nil {
		b.reply(ctx, chatID, "The PC sent an image I could not decode.")
		return
	}
	if err := b.api.SendPhoto(ctx, chatID, res.Binary.Filename, data, record.Name+" · "+time.Now().Format("15:04:05")); err != nil {
		b.log.Warn("cannot send photo", "error", err)
		b.reply(ctx, chatID, "I captured the screen but could not upload it to Telegram.")
	}
}

// cmdDecide answers the oldest pending approval by command rather than button.
func (b *Bot) cmdDecide(ctx context.Context, chatID, userID int64, approve bool) {
	pending := b.approval.PendingForUser(userID)
	if len(pending) == 0 {
		b.reply(ctx, chatID, "Nothing is waiting for your approval.")
		return
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].CreatedAt.Before(pending[j].CreatedAt) })
	oldest := pending[0]

	if _, err := b.approval.Decide(ctx, oldest.ID, userID, approve); err != nil {
		b.reply(ctx, chatID, "That request is no longer waiting for an answer.")
		return
	}
	verb := "Rejected"
	if approve {
		verb = "Approved"
	}
	b.replyHTML(ctx, chatID, verb+": "+code(oldest.Tool))
}

func (b *Bot) cmdCancel(ctx context.Context, chatID, userID int64) {
	queued := b.drainInbox(ctx, userID, chatID)
	cancelled := b.approval.CancelAllForUser(ctx, userID)
	stopped := b.sessions.Cancel(userID)

	var parts []string
	if stopped {
		parts = append(parts, "stopped what I was doing")
	}
	if queued > 0 {
		parts = append(parts, fmt.Sprintf("dropped %d queued message%s", queued, plural(queued)))
	}
	if cancelled > 0 {
		parts = append(parts, fmt.Sprintf("cancelled %d pending request%s", cancelled, plural(cancelled)))
	}
	if len(parts) == 0 {
		b.reply(ctx, chatID, "Nothing to cancel.")
		return
	}
	b.reply(ctx, chatID, "Done — "+strings.Join(parts, ", ")+".")
}

func (b *Bot) cmdClear(ctx context.Context, chatID, userID int64) {
	if err := b.store.CloseConversation(ctx, userID); err != nil {
		b.reply(ctx, chatID, "I could not clear the conversation.")
		return
	}
	b.reply(ctx, chatID, "Conversation cleared. I have forgotten the context, though the audit log keeps a record.")
}

// ---------------------------------------------------------------------------
// Natural language
// ---------------------------------------------------------------------------

// handleConversation runs one agent turn for a plain-language message.
func (b *Bot) handleConversation(ctx context.Context, req turnRequest) {
	chatID, userID, text := req.chatID, req.userID, req.text

	record, err := b.selectedAgent(ctx, userID)
	if err != nil {
		b.reportNoAgent(ctx, chatID, err)
		return
	}
	// The specification is explicit that the assistant must never imply an
	// operation ran while the PC was unreachable, so an offline agent is
	// answered here rather than by the model.
	if !b.hub.Online(record.ID) {
		b.replyHTML(ctx, chatID, offlineText(record))
		return
	}

	// The inbox worker runs one turn per user at a time, so this only fails if
	// something else has already claimed the slot.
	sess, turnCtx, ok := b.sessions.Begin(ctx, userID)
	if !ok {
		b.reply(ctx, chatID, "I am still working on your previous message. Send /cancel to stop it.")
		return
	}
	defer b.sessions.End(userID)

	conv, err := b.store.ActiveConversation(turnCtx, userID, record.ID)
	if err != nil {
		b.log.Error("cannot open conversation", "error", err)
		b.reply(ctx, chatID, "I could not open the conversation store.")
		return
	}

	_ = b.api.SendChatAction(turnCtx, chatID, "typing")
	status, err := b.api.SendMessage(turnCtx, chatID, "🔄 Working…", nil)
	if err == nil {
		sess.StatusMessageID = status.MessageID
	}

	ui := newTurnUI(b, chatID, userID, sess)
	defer ui.stop()

	b.audit.Record(turnCtx, audit.Event{
		UserID: userID, AgentID: record.ID, ConversationID: conv.ID,
		Event: "user_message", Status: "received",
	})

	result, err := b.orch.Run(turnCtx, ai.Turn{
		ConversationID: conv.ID, UserID: userID, ChatID: chatID, AgentID: record.ID,
		AgentName: record.Name, Text: text,
	}, ui)

	ui.stop()
	// The status message must reflect what actually happened. Editing it to
	// "Done" before inspecting the outcome told the user a failed turn had
	// succeeded — which is exactly the claim the assistant is forbidden to make.
	if sess.StatusMessageID != 0 {
		_ = b.api.EditMessageText(context.WithoutCancel(turnCtx), chatID,
			sess.StatusMessageID, turnStatusText(err), nil)
	}

	switch {
	case errors.Is(err, context.Canceled):
		b.reply(ctx, chatID, "Stopped.")
	case errors.Is(err, ai.ErrNoAgent):
		b.reportNoAgent(ctx, chatID, errAgentUnavailable)
	case err != nil:
		b.log.Error("turn failed", "user_id", userID, "error", err)
		b.tracer.CaptureError(turnCtx, err, map[string]string{
			"stage": "conversation_turn", "agent_id": record.ID,
			"conversation_id": conv.ID,
		})
		b.audit.Record(ctx, audit.Event{
			UserID: userID, AgentID: record.ID, ConversationID: conv.ID,
			Event: "turn_failed", Status: "error", ErrorCode: protocol.ErrInternal,
		})
		b.replyHTML(ctx, chatID, explainTurnFailure(err).render())
	default:
		b.sendAnswer(ctx, chatID, result.Text)
	}
}

// turnStatusText renders the final state of the progress message.
func turnStatusText(err error) string {
	switch {
	case err == nil:
		return "✅ Done"
	case errors.Is(err, context.Canceled):
		return "🚫 Stopped"
	case errors.Is(err, ai.ErrNoAgent):
		return "🔴 No PC available"
	default:
		return "❌ Failed"
	}
}

// ---------------------------------------------------------------------------
// Callbacks
// ---------------------------------------------------------------------------

func (b *Bot) handleCallback(ctx context.Context, query *CallbackQuery) {
	var chatID int64
	if query.Message != nil && query.Message.Chat != nil {
		chatID = query.Message.Chat.ID
	}
	if !b.authorise(ctx, query.From, chatID) {
		_ = b.api.AnswerCallbackQuery(ctx, query.ID, "Unauthorized.", true)
		return
	}
	action, id, ok := parseCallback(query.Data)
	if !ok {
		_ = b.api.AnswerCallbackQuery(ctx, query.ID, "", false)
		return
	}

	switch action {
	case callbackApprove, callbackReject:
		b.decideFromButton(ctx, query, id, action == callbackApprove)
	case callbackSelect:
		record, err := b.store.GetAgent(ctx, id)
		if err != nil {
			_ = b.api.AnswerCallbackQuery(ctx, query.ID, "That computer is no longer paired.", true)
			return
		}
		_ = b.api.AnswerCallbackQuery(ctx, query.ID, record.Name, false)
		b.selectAgent(ctx, chatID, query.From.ID, record)
	default:
		_ = b.api.AnswerCallbackQuery(ctx, query.ID, "", false)
	}
}

func (b *Bot) decideFromButton(ctx context.Context, query *CallbackQuery, approvalID string, approve bool) {
	_, err := b.approval.Decide(ctx, approvalID, query.From.ID, approve)
	switch {
	case errors.Is(err, security.ErrApprovalNotFound), errors.Is(err, security.ErrApprovalSettled):
		_ = b.api.AnswerCallbackQuery(ctx, query.ID, "That request has already been answered or has expired.", true)
		if query.Message != nil && query.Message.Chat != nil {
			_ = b.api.EditMessageReplyMarkup(ctx, query.Message.Chat.ID, query.Message.MessageID, nil)
		}
		return
	case errors.Is(err, security.ErrNotOwner):
		// Another authorised user cannot answer someone else's prompt.
		_ = b.api.AnswerCallbackQuery(ctx, query.ID, "This request was addressed to a different user.", true)
		return
	case err != nil:
		_ = b.api.AnswerCallbackQuery(ctx, query.ID, "I could not record that answer.", true)
		return
	}
	if approve {
		_ = b.api.AnswerCallbackQuery(ctx, query.ID, "Approved", false)
	} else {
		_ = b.api.AnswerCallbackQuery(ctx, query.ID, "Rejected", false)
	}
}

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

// selectedAgent resolves which PC the user is controlling, defaulting to the
// only paired computer when there is exactly one.
func (b *Bot) selectedAgent(ctx context.Context, userID int64) (*storage.Agent, error) {
	user, err := b.store.GetUser(ctx, userID)
	if err == nil && user.SelectedAgentID != "" {
		if record, err := b.store.GetAgent(ctx, user.SelectedAgentID); err == nil && !record.Revoked {
			return record, nil
		}
	}
	agents, err := b.store.ListAgents(ctx)
	if err != nil {
		return nil, err
	}
	if len(agents) == 0 {
		return nil, errAgentUnavailable
	}
	if len(agents) == 1 {
		_ = b.store.SelectAgent(ctx, userID, agents[0].ID)
		return agents[0], nil
	}
	// With several computers paired, guessing would be worse than asking.
	for _, a := range agents {
		if b.hub.Online(a.ID) {
			_ = b.store.SelectAgent(ctx, userID, a.ID)
			return a, nil
		}
	}
	return nil, errAgentUnavailable
}

func (b *Bot) reportNoAgent(ctx context.Context, chatID int64, err error) {
	if errors.Is(err, errAgentUnavailable) {
		b.replyHTML(ctx, chatID, "No PC is paired yet.\n\n"+
			"Run the agent on the computer you want to control. It prints a six-digit code; send it here as "+
			code("/pair 123456")+".")
		return
	}
	b.reply(ctx, chatID, "I could not work out which computer to use. Send /pc to pick one.")
}

// callTool runs one tool for a command the user typed directly, with no model
// in the loop. The explicit command is the consent, so there is no second
// approval prompt — but the permission gate still applies, so a tool that is
// disabled or refused by policy stays refused, and the call is still audited.
func (b *Bot) callTool(ctx context.Context, userID int64, record *storage.Agent, tool string, args json.RawMessage) (*protocol.ToolResult, error) {
	decision, permErr := b.perms.Decide(tool, args)
	if permErr != nil {
		return nil, errors.New(permErr.Message)
	}
	requestID := protocol.NewID("req")
	started := time.Now()

	callCtx, cancel := context.WithTimeout(ctx, decision.Tool.Timeout+10*time.Second)
	defer cancel()

	res, err := b.hub.Call(callCtx, record.ID, &protocol.ToolRequest{
		Type: protocol.TypeToolRequest, RequestID: requestID, Tool: tool,
		Arguments: args, TimeoutMS: decision.Tool.Timeout.Milliseconds(),
		Approved: true,
	}, nil)

	status, errCode := "success", ""
	if err != nil {
		status, errCode = "failed", protocol.ErrExecutionFailed
		if errors.Is(err, agent.ErrAgentOffline) {
			errCode = protocol.ErrAgentOffline
		}
	} else if !res.Success {
		status = "failed"
		if res.Error != nil {
			errCode = res.Error.Code
		}
	}
	b.audit.Record(ctx, audit.Event{
		UserID: userID, AgentID: record.ID, RequestID: requestID,
		Event: "tool_executed_direct", Tool: tool, Arguments: args,
		ApprovalRequired: false, Status: status, ErrorCode: errCode,
		Duration: time.Since(started),
	})
	return res, err
}

// offlineText is the message shown whenever the PC cannot be reached
// (specification section 39).
func offlineText(record *storage.Agent) string {
	lines := []string{
		"🔴 " + bold(record.Name) + " is offline.",
		"",
		"I cannot run anything on it right now.",
	}
	if !record.LastSeenAt.IsZero() {
		lines = append(lines, "", "Last connection: "+record.LastSeenAt.Local().Format("2006-01-02 15:04:05"))
	}
	return strings.Join(lines, "\n")
}

// NotifyPairing tells the authorised users that a new PC is asking to be
// paired. The code itself is never included: it must be read off the PC's own
// screen, which is what proves the person has physical access to it.
func (b *Bot) NotifyPairing(ctx context.Context, p *storage.Pairing, userIDs []int64) {
	text := strings.Join([]string{
		"🔌 " + bold("A computer is asking to be paired"),
		"",
		"Name: " + code(p.Name),
		"OS: " + escapeHTML(p.OS+" "+p.Arch),
		"",
		"If this is you, read the six-digit code printed on that computer and send it here as " +
			code("/pair 123456") + ".",
		"",
		"If it is not, ignore this message. Nothing happens without the code.",
	}, "\n")
	for _, userID := range userIDs {
		b.replyHTML(ctx, b.chatFor(userID), text)
	}
}

// AnnouncePresence tells users when their selected PC comes back or drops off,
// so an offline machine is never a silent surprise.
func (b *Bot) AnnouncePresence(ctx context.Context, agentID string, online bool, userIDs []int64) {
	record, err := b.store.GetAgent(ctx, agentID)
	if err != nil {
		return
	}
	text := "🔴 " + bold(record.Name) + " went offline."
	if online {
		text = "🟢 " + bold(record.Name) + " is online."
	}
	for _, userID := range userIDs {
		user, err := b.store.GetUser(ctx, userID)
		// Only tell a user about the machine they are actually controlling.
		if err != nil || user.SelectedAgentID != agentID {
			continue
		}
		b.replyHTML(ctx, b.chatFor(userID), text)
	}
}
