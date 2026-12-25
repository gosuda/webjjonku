package hub

import (
	"fmt"
	"time"

	"gosuda.org/webjjonku/internal/mcpserver"
	"gosuda.org/webjjonku/internal/transport"
	"gosuda.org/webjjonku/internal/tunnel"
)

func (h *Hub) broadcast(ev Event) {
	if h.onEvent != nil {
		h.onEvent(ev)
	}
	msg := Message{Type: MsgTypeEvent, Event: &ev}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, sub := range h.subs {
		select {
		case sub.ch <- msg:
		default:
			// Drop slow subscriber event instead of blocking tool execution.
		}
	}
}

func tunnelEventToHubEvent(ev tunnel.Event) (Event, bool) {
	event := Event{Time: ev.Time, Kind: "relay", Summary: ev.Summary}
	switch ev.State {
	case tunnel.StateReady, tunnel.StateDownloading, tunnel.StateConnecting, tunnel.StatePendingApproval:
		event.Level = "info"
	case tunnel.StateWarning, tunnel.StateDisconnected, tunnel.StateFailed:
		event.Level = "warn"
		if ev.Err != nil {
			event.Error = ev.Err.Error()
		}
	default:
		return Event{}, false
	}
	return event, true
}

func httpLogToHubEvent(ev transport.HTTPLogEvent) Event {
	level := "info"
	switch {
	case ev.Status >= 500:
		level = "error"
	case ev.Status >= 400:
		level = "warn"
	}

	verboseOnly := ev.Status < 400 && (ev.IsHealth || ev.RPCMethod == "tools/call")
	summary := fmt.Sprintf("%s %s %d (%dms)", ev.Method, ev.Path, ev.Status, ev.DurationMs)
	if ev.RPCMethod != "" {
		summary += " rpc=" + ev.RPCMethod
	}
	if ev.ChatID != "" {
		summary += " chat=" + ev.ChatID
	}
	if ev.Error != "" {
		summary += " err=" + ev.Error
	}

	return Event{
		Time:        ev.Time,
		Level:       level,
		Kind:        "http",
		Summary:     summary,
		VerboseOnly: verboseOnly,
		Method:      ev.Method,
		Path:        ev.Path,
		StatusCode:  ev.Status,
		DurationMs:  ev.DurationMs,
		RPCMethod:   ev.RPCMethod,
		ChatID:      ev.ChatID,
		Error:       ev.Error,
	}
}

func runtimeEventToHubEvent(eventType string, payload any) (Event, bool) {
	switch eventType {
	case "tool_live":
		if tl, ok := payload.(mcpserver.ToolLiveEvent); ok {
			return toolLiveToHubEvent(tl), true
		}
	case "audit":
		// When tool_live is emitted alongside audit by the middleware pipeline,
		// ignore audit here to avoid duplicate lines; keep helper for direct tests.
		return Event{}, false
	case "tool_call":
		if m, ok := payload.(map[string]any); ok {
			return toolCallToHubEvent(m)
		}
	}
	return Event{}, false
}

func toolLiveToHubEvent(tl mcpserver.ToolLiveEvent) Event {
	level := "info"
	if tl.Status == "error" {
		level = "warn"
	}
	summary := fmt.Sprintf("tool %s (%s, %dms)", tl.Tool, tl.Status, tl.DurationMs)
	if tl.ChatID != "" {
		summary += " chat=" + tl.ChatID
	}
	return Event{
		Time:        tl.Time,
		Level:       level,
		Kind:        "tool",
		Summary:     summary,
		DurationMs:  tl.DurationMs,
		ChatID:      tl.ChatID,
		Tool:        tl.Tool,
		ToolStatus:  tl.Status,
		Workspace:   tl.Workspace,
		TargetPath:  tl.TargetPath,
		TargetExtra: tl.TargetExtra,
		Command:     tl.Command,
		Pattern:     tl.Pattern,
		Action:      tl.Action,
		Count:       tl.Count,
		Error:       tl.Error,
		Meta:        tl.Meta,
		Entries:     tl.Entries,
		Body:        tl.Body,
		Diagnostics: tl.Diagnostics,
		Diffs:       tl.Diffs,
	}
}

func toolCallToHubEvent(m map[string]any) (Event, bool) {
	tool, _ := m["tool"].(string)
	status, _ := m["status"].(string)
	chatID, _ := m["chatId"].(string)
	if chatID == "" {
		chatID, _ = m["chat_id"].(string)
	}
	if tool == "" {
		return Event{}, false
	}
	summary := fmt.Sprintf("tool %s (%s)", tool, status)
	if chatID != "" {
		summary += " chat=" + chatID
	}
	return Event{
		Time:       time.Now().UTC(),
		Level:      "info",
		Kind:       "tool",
		ChatID:     chatID,
		Tool:       tool,
		ToolStatus: status,
		Summary:    summary,
	}, true
}
