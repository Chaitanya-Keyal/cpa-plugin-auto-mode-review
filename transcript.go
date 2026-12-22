package main

import (
	"strings"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
)

const omissionMarker = `{"meta":"earlier turns omitted"}`

var (
	contextKeys  = []string{"permission_mode", "platform", "live_cwd", "home_dir", "trusted_directories", "rules", "auto_mode"}
	gitStateKeys = []string{"cwd", "root", "branch", "default_branch", "visibility"}
)

type transcriptLine struct {
	text        string
	size        int
	fromUser    bool
	question    bool
	intervening bool // intact non-human context, never an answer
}

func renderContext(raw json.RawMessage) string {
	var context map[string]json.RawMessage
	_ = json.Unmarshal(raw, &context)
	selected := map[string]any{}
	for _, key := range contextKeys {
		if value, ok := context[key]; ok {
			selected[key] = value
		}
	}
	if rules, ok := context["rules"]; ok {
		selected["rules"] = withoutToolsNarrowing(rules)
	}
	var gitState map[string]json.RawMessage
	if json.Unmarshal(context["git_state"], &gitState) == nil && gitState != nil {
		reduced := map[string]json.RawMessage{}
		for _, key := range gitStateKeys {
			if value, ok := gitState[key]; ok {
				reduced[key] = value
			}
		}
		selected["git_state"] = reduced
	}
	return encode(selected)
}

// withoutToolsNarrowing drops the deny rules Claude Code adds for each tool --tools leaves out. It refuses those
// calls whatever the verdict, and a reviewer reading the list took it to deny other tools. Every other rule stays.
func withoutToolsNarrowing(raw json.RawMessage) any {
	var rules map[string]json.RawMessage
	var deny []json.RawMessage
	if json.Unmarshal(raw, &rules) != nil || json.Unmarshal(rules["deny"], &deny) != nil {
		return raw
	}
	kept := []json.RawMessage{}
	for _, rule := range deny {
		var parsed struct {
			Source string `json:"source"`
		}
		if json.Unmarshal(rule, &parsed) != nil || parsed.Source != "toolsNarrowing" {
			kept = append(kept, rule)
		}
	}
	if len(kept) == len(deny) {
		return raw
	}
	rules["deny"] = json.RawMessage(encode(kept))
	return rules
}

func renderTranscript(messages []claudeMessage, cfg *pluginConfig) string {
	// An entry longer than its share of the budget would be dropped whole, so each is capped at a quarter of it.
	entryLimit := min(cfg.TranscriptEntryCharLimit, max(cfg.TranscriptCharBudget/4, 1))
	resultLimit := min(cfg.ToolResultCharLimit, max(cfg.TranscriptCharBudget/4, 1))
	var opening, later []transcriptLine
	for i, message := range messages {
		lines := messageLines(message, entryLimit, resultLimit)
		if i == 0 {
			opening = lines
		} else {
			later = append(later, lines...)
		}
	}
	return strings.Join(linesWithinBudget(opening, later, cfg.TranscriptCharBudget), "\n")
}

func messageLines(message claudeMessage, entryLimit, resultLimit int) []transcriptLine {
	if message.Role != "user" && message.Role != "assistant" {
		return nil
	}
	var text string
	if json.Unmarshal(message.Content, &text) == nil {
		return []transcriptLine{textLine(message.Role, text, entryLimit)}
	}
	var blocks []contentBlock
	_ = json.Unmarshal(message.Content, &blocks)
	var lines []transcriptLine
	for _, block := range blocks {
		switch block.Type {
		case "text":
			lines = append(lines, textLine(message.Role, block.Text, entryLimit))
		case "tool_use":
			var input any = block.Input
			rendered := encode(block.Input)
			complete := utf8.RuneCountInString(rendered) <= entryLimit
			if !complete {
				input = clipped(rendered, entryLimit)
			}
			line := newLine(map[string]any{"assistant_tool_call": map[string]any{"name": block.Name, "input": input}}, false)
			line.intervening = complete && message.Role == "assistant"
			lines = append(lines, line)
		case "tool_result":
			text := contentText(block.Content)
			line := newLine(map[string]string{"tool_result": clipped(text, resultLimit)}, false)
			// contentText flattens lists and skips images. Only a single intact
			// text result can be retained between a question and a reply.
			var parts []contentBlock
			single := len(block.Content) > 0 && block.Content[0] == '"' ||
				json.Unmarshal(block.Content, &parts) == nil && len(parts) == 1 && parts[0].Type == "text"
			line.intervening = single && message.Role == "user" && utf8.RuneCountInString(text) <= resultLimit && noticeEnd(strings.TrimSpace(text)) == ""
			lines = append(lines, line)
		case "compaction":
			var summary string
			_ = json.Unmarshal(block.Content, &summary)
			lines = append(lines, newLine(map[string]string{"conversation_summary": clipped(summary, entryLimit)}, false))
		case "thinking", "redacted_thinking":
			// Not part of the visible conversation.
		default:
			lines = append(lines, transcriptLine{text: omissionMarker, size: len(omissionMarker) + 1})
		}
	}
	return lines
}

// Keep notices visible, but do not present them as the user's own words.
func textLine(role, text string, limit int) transcriptLine {
	trimmed := strings.TrimSpace(text)
	if role != "user" {
		line := newLine(map[string]string{role: clipped(text, limit)}, false)
		// Recognize a bold question without changing the text sent for review.
		for _, bold := range []string{"**", "__"} {
			if inner, ok := strings.CutSuffix(trimmed, bold); ok && strings.Contains(inner, bold) {
				trimmed = inner
				break
			}
		}
		line.question = strings.HasSuffix(trimmed, "?") && strings.Count(trimmed, "?") == 1 && utf8.RuneCountInString(text) <= limit
		return line
	}
	if strings.HasPrefix(trimmed, "This session is being continued from a previous conversation that ran out of context.") {
		return newLine(map[string]string{"conversation_summary": clipped(text, limit)}, false)
	}
	reminder := false
	if end := noticeEnd(trimmed); end != "" {
		role = "notice"
		_, rest, found := strings.Cut(trimmed, end)
		rest = strings.TrimSpace(rest)
		// Claude Code may concatenate several system reminders in one block.
		for end == "</system-reminder>" && noticeEnd(rest) == end {
			_, rest, found = strings.Cut(rest, end)
			rest = strings.TrimSpace(rest)
		}
		reminder = end == "</system-reminder>" && found && rest == ""
		// Keep a possible correction in the user budget. A delimiter inside
		// untrusted text is not proof the suffix came from a human.
		if found && rest != "" {
			role = "mixed_notice_and_user_text"
		}
	}
	if runes := []rune(text); len(runes) > limit {
		text = string(runes[:limit/2]) + " [middle truncated] " + string(runes[len(runes)-(limit-limit/2):])
		reminder = false
	}
	line := newLine(map[string]string{role: text}, role != "notice")
	line.intervening = reminder
	return line
}

func noticeEnd(text string) string {
	switch {
	case strings.HasPrefix(text, "<system-reminder>"), strings.HasPrefix(text, "<system-reminder "):
		return "</system-reminder>"
	case strings.HasPrefix(text, "<teammate-message>"), strings.HasPrefix(text, "<teammate-message "):
		return "</teammate-message>"
	case strings.HasPrefix(text, "<task-notification>"), strings.HasPrefix(text, "<task-notification "):
		return "</task-notification>"
	case strings.HasPrefix(text, "Another Claude session sent a message:\n<cross-session-message"),
		strings.HasPrefix(text, "<cross-session-message "):
		return "</cross-session-message>"
	case strings.HasPrefix(text, "[Cross-session idle notice]"):
		return "\n"
	case strings.HasPrefix(text, "[Request interrupted by user]"), strings.HasPrefix(text, "[Request interrupted by user for tool use]"):
		return "]"
	}
	return ""
}

func newLine(value any, fromUser bool) transcriptLine {
	text := encode(value)
	return transcriptLine{text: text, size: utf8.RuneCountInString(text) + 1, fromUser: fromUser}
}

func clipped(text string, limit int) string {
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit]) + " [truncated]"
	}
	return text
}

// linesWithinBudget keeps the opening's newest lines, then the user's own later lines, then the newest other
// lines, each within its share of the budget, and marks each gap.
func linesWithinBudget(opening, later []transcriptLine, budget int) []string {
	if totalSize(opening)+totalSize(later) <= budget {
		return texts(append(append([]transcriptLine{}, opening...), later...))
	}
	keptOpening := opening[len(opening)-newestWithin(opening, budget/2):]
	markerSize := utf8.RuneCountInString(omissionMarker) + 1
	forLater := budget - totalSize(keptOpening) - markerSize
	kept := make([]bool, len(later))
	userCost := 0
	for i := len(later) - 1; i >= 0; i-- {
		if !later[i].fromUser {
			continue
		}
		if userCost+later[i].size+markerSize > forLater/2 {
			break
		}
		userCost += later[i].size + markerSize
		kept[i] = true
	}
	// Keep the question plus up to four intact tool or reminder entries as context.
	// Never displace a later user correction or splice across a gap.
	for i := len(later) - 1; i > 0; i-- {
		if !kept[i] || !later[i].fromUser {
			continue
		}
		j := i - 1
		for j > 0 && i-j <= 4 && later[j].intervening {
			j--
		}
		cost := totalSize(later[j:i])
		if !later[j].question || userCost+cost > forLater/2 {
			continue
		}
		for k := j; k < i; k++ {
			kept[k] = true
		}
		userCost += cost
	}
	newestStart, restCost := len(later), 0
	for i := len(later) - 1; i >= 0; i-- {
		if !kept[i] {
			restCost += later[i].size
		}
		if restCost > forLater-userCost {
			break
		}
		newestStart = i
	}
	out := texts(keptOpening)
	previous := -1
	for i, line := range later {
		if i < newestStart && !kept[i] {
			continue
		}
		if i != previous+1 || (previous == -1 && len(keptOpening) < len(opening)) {
			out = append(out, omissionMarker)
		}
		out = append(out, line.text)
		previous = i
	}
	if previous == -1 {
		out = append(out, omissionMarker)
	}
	return out
}

func newestWithin(lines []transcriptLine, budget int) int {
	count, total := 0, 0
	for i := len(lines) - 1; i >= 0 && total+lines[i].size <= budget; i-- {
		total += lines[i].size
		count++
	}
	return count
}

func totalSize(lines []transcriptLine) int {
	total := 0
	for _, line := range lines {
		total += line.size
	}
	return total
}

func texts(lines []transcriptLine) []string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = line.text
	}
	return out
}
