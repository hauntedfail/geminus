package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

// encodeQuestionAnswer marshals a structured QuestionAnswerPayload into the
// canonical JSON string carried inside AnswerEnvelope.Decision or Honcho answer content.
func encodeQuestionAnswer(answers map[string]string, cancelled bool) string {
	payload := p2pwire.QuestionAnswerPayload{
		Answers:   answers,
		Cancelled: cancelled,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return `{"cancelled":true}`
	}
	return string(raw)
}

func effectiveQuestions(ask p2pwire.AskPayload) []p2pwire.AskQuestion {
	if len(ask.Questions) > 0 {
		return ask.Questions
	}
	qtext := strings.TrimSpace(ask.Question)
	if qtext == "" {
		qtext = "Agent question"
	}
	opts := make([]p2pwire.AskOption, 0, len(ask.Choices))
	for _, c := range ask.Choices {
		if s := strings.TrimSpace(c); s != "" {
			opts = append(opts, p2pwire.AskOption{Label: s})
		}
	}
	return []p2pwire.AskQuestion{{
		ID:         "q0",
		Header:     strings.TrimSpace(ask.Tool),
		Question:   qtext,
		Options:    opts,
		AllowOther: true,
	}}
}

func permissionMenuConfig(who string, ask p2pwire.AskPayload) menuConfig {
	choices := ask.Choices
	if len(choices) == 0 {
		choices = []string{"allow", "deny"}
	}
	items := make([]menuItem, 0, len(choices))
	hotkeys := map[rune]string{}
	for _, c := range choices {
		label, desc, hk := askChoiceMeta(c)
		items = append(items, menuItem{value: c, label: label, desc: desc})
		if hk != 0 {
			hotkeys[hk] = c
		}
	}
	title := fmt.Sprintf("Permission · %s", oneLine(who))
	if t := oneLine(ask.Tool); t != "" {
		title += fmt.Sprintf(" [%s]", t)
	}
	details := strings.TrimSpace(ask.Question)
	if d := strings.TrimSpace(ask.Detail); d != "" {
		if details != "" {
			details += "\n" + d
		} else {
			details = d
		}
	}
	return menuConfig{
		title:    title,
		subtitle: "Choose an offered answer · PgUp/PgDn read details",
		details:  sanitize(details),
		noSearch: true,
		hotkeys:  hotkeys,
		items:    items,
	}
}

func questionMenuConfig(who string, q p2pwire.AskQuestion, idx, total int) menuConfig {
	title := fmt.Sprintf("Question · %s", oneLine(who))
	if total > 1 {
		title = fmt.Sprintf("Question %d/%d · %s", idx+1, total, oneLine(who))
	}
	if h := oneLine(q.Header); h != "" {
		title += fmt.Sprintf(" [%s]", h)
	}
	qText := sanitize(strings.TrimSpace(q.Question))
	if len(q.Options) == 0 {
		return menuConfig{
			title:             title,
			customTitle:       title,
			customSubtitle:    qText,
			customPlaceholder: "Type your answer…",
			customEmptyErr:    "enter an answer, or press Esc to cancel",
			noSearch:          true,
			startInCustom:     true,
			keepLiteralCustom: true,
		}
	}
	items := make([]menuItem, 0, len(q.Options)+1)
	for _, opt := range q.Options {
		items = append(items, menuItem{
			value: opt.Label,
			label: opt.Label,
			desc:  opt.Description,
		})
	}
	if q.AllowOther || len(items) > 0 {
		items = append(items, menuItem{
			value:  "__other__",
			label:  "Other…",
			desc:   "Type a custom answer",
			custom: true,
		})
	}
	subtitle := "Select an option or choose Other to type an answer"
	if q.MultiSelect {
		subtitle = "Space/number to toggle multiple · Enter to submit"
	}
	return menuConfig{
		title:             title,
		subtitle:          subtitle,
		details:           qText,
		customTitle:       title,
		customSubtitle:    qText,
		customPlaceholder: "Type your custom answer…",
		customEmptyErr:    "enter an answer, or press Esc to go back",
		noSearch:          true,
		multiSelect:       q.MultiSelect,
		keepLiteralCustom: true,
		items:             items,
	}
}

// promptAskInLive drives the full-screen TUI picker/input for either a
// tool permission ask or a structured multi-question agent prompt.
func promptAskInLive(ctx context.Context, lv *live, pr *Printer, who string, ask p2pwire.AskPayload) (string, bool) {
	if ask.EffectiveKind() == p2pwire.AskKindPermission {
		if pr != nil {
			head := fmt.Sprintf("! %s asks", oneLine(who))
			if t := oneLine(ask.Tool); t != "" {
				head += fmt.Sprintf(" [%s]", t)
			}
			if q := strings.TrimSpace(ask.Question); q != "" {
				pr.line(pr.warn(head + ": " + oneLine(q)))
			}
		}
		picked, ok := lv.selectOption(ctx, permissionMenuConfig(who, ask))
		if !ok || strings.TrimSpace(picked) == "" {
			if pr != nil {
				pr.line(pr.dim("→ permission cancelled (denied)"))
			}
			return "deny", false
		}
		if pr != nil {
			pr.line(pr.dim("→ " + picked))
		}
		return picked, true
	}

	questions := effectiveQuestions(ask)
	answers := make(map[string]string, len(questions))
	for i, q := range questions {
		if pr != nil {
			hdr := fmt.Sprintf("? %s asks", oneLine(who))
			if len(questions) > 1 {
				hdr = fmt.Sprintf("? %s (%d/%d)", oneLine(who), i+1, len(questions))
			}
			if h := oneLine(q.Header); h != "" {
				hdr += fmt.Sprintf(" [%s]", h)
			}
			pr.line(pr.accent(hdr + ": ") + sanitize(q.Question))
		}
		picked, ok := lv.selectOption(ctx, questionMenuConfig(who, q, i, len(questions)))
		if !ok || strings.TrimSpace(picked) == "" {
			if pr != nil {
				pr.line(pr.dim("→ question cancelled"))
			}
			return encodeQuestionAnswer(nil, true), false
		}
		answers[q.Question] = strings.TrimSpace(picked)
		if pr != nil {
			pr.line(pr.dim("→ " + sanitize(picked)))
		}
	}
	return encodeQuestionAnswer(answers, false), true
}

func resolveLineQuestionAnswer(raw string, q p2pwire.AskQuestion) (string, bool) {
	text := strings.TrimSpace(raw)
	if text == "" || strings.EqualFold(text, "/cancel") || strings.EqualFold(text, "cancel") {
		return "", false
	}
	if len(q.Options) == 0 {
		return text, true
	}
	if q.MultiSelect {
		parts := strings.Split(text, ",")
		var resolved []string
		for _, p := range parts {
			tok := strings.TrimSpace(p)
			if tok == "" {
				continue
			}
			if n, err := strconv.Atoi(tok); err == nil && n >= 1 && n <= len(q.Options) {
				resolved = append(resolved, q.Options[n-1].Label)
			} else {
				resolved = append(resolved, tok)
			}
		}
		if len(resolved) == 0 {
			return "", false
		}
		return strings.Join(resolved, ", "), true
	}
	if n, err := strconv.Atoi(text); err == nil && n >= 1 && n <= len(q.Options) {
		return q.Options[n-1].Label, true
	}
	for _, opt := range q.Options {
		if strings.EqualFold(opt.Label, text) {
			return opt.Label, true
		}
	}
	return text, true
}

// promptAskInLineMode handles a permission ask or agent question over line-mode
// stdin/stdout (piped sessions, dumb terminals, and automated E2E tests).
func promptAskInLineMode(ctx context.Context, lines <-chan string, out io.Writer, who string, ask p2pwire.AskPayload) (string, bool) {
	if ask.EffectiveKind() == p2pwire.AskKindPermission {
		choices := ask.Choices
		if len(choices) == 0 {
			choices = []string{"allow", "deny"}
		}
		fmt.Fprintf(out, "\n! %s permission [%s]: %s\n", oneLine(who), oneLine(ask.Tool), strings.TrimSpace(ask.Question))
		if d := strings.TrimSpace(ask.Detail); d != "" {
			fmt.Fprintf(out, "%s\n", d)
		}
		for i, c := range choices {
			fmt.Fprintf(out, "  %d. %s\n", i+1, c)
		}
		fmt.Fprintf(out, "answer (%s): ", strings.Join(choices, "/"))
		select {
		case <-ctx.Done():
			return "deny", false
		case raw, ok := <-lines:
			if !ok {
				return "deny", false
			}
			if choice, matched := parseAskAnswerFor(raw, choices); matched {
				return choice, true
			}
			return "deny", false
		}
	}

	questions := effectiveQuestions(ask)
	answers := make(map[string]string, len(questions))
	for i, q := range questions {
		hdr := fmt.Sprintf("? %s", oneLine(who))
		if len(questions) > 1 {
			hdr = fmt.Sprintf("? %s (%d/%d)", oneLine(who), i+1, len(questions))
		}
		if h := oneLine(q.Header); h != "" {
			hdr += fmt.Sprintf(" [%s]", h)
		}
		fmt.Fprintf(out, "\n%s: %s\n", hdr, strings.TrimSpace(q.Question))
		for oi, opt := range q.Options {
			if opt.Description != "" {
				fmt.Fprintf(out, "  %d. %s — %s\n", oi+1, opt.Label, opt.Description)
			} else {
				fmt.Fprintf(out, "  %d. %s\n", oi+1, opt.Label)
			}
		}
		if len(q.Options) > 0 {
			if q.MultiSelect {
				fmt.Fprintf(out, "answer (numbers comma-separated or custom text): ")
			} else {
				fmt.Fprintf(out, "answer (number, option, or custom text): ")
			}
		} else {
			fmt.Fprintf(out, "answer: ")
		}
		select {
		case <-ctx.Done():
			return encodeQuestionAnswer(nil, true), false
		case raw, ok := <-lines:
			if !ok {
				return encodeQuestionAnswer(nil, true), false
			}
			ans, valid := resolveLineQuestionAnswer(raw, q)
			if !valid {
				return encodeQuestionAnswer(nil, true), false
			}
			answers[q.Question] = ans
		}
	}
	return encodeQuestionAnswer(answers, false), true
}
