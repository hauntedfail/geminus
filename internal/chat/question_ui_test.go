package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
	"github.com/SIDECHANNEL1/geminus/internal/wire"
)

func TestSelectMenuMultiSelectAndCustomOther(t *testing.T) {
	done := make(chan menuResult, 1)
	m := newSelectMenu(menuConfig{
		title:             "Question · sibyl",
		details:           "Pick features",
		noSearch:          true,
		multiSelect:       true,
		keepLiteralCustom: true,
		items: []menuItem{
			{value: "AskUI", label: "AskUI", desc: "Agent questions"},
			{value: "Notify", label: "Notify", desc: "Terminal alerts"},
			{value: "__other__", label: "Other…", desc: "Custom", custom: true},
		},
	}, done)

	if closed := m.handleKey(key{Kind: keyRune, R: ' '}); closed {
		t.Fatalf("space should toggle without closing")
	}
	m.handleKey(key{Kind: keyDown})
	if closed := m.handleKey(key{Kind: keyRune, R: ' '}); closed {
		t.Fatalf("second space should toggle without closing")
	}
	if closed := m.handleKey(key{Kind: keyEnter}); !closed {
		t.Fatalf("enter should submit multi-select choices")
	}
	res := <-done
	if !res.ok || res.value != "AskUI, Notify" {
		t.Fatalf("multiSelect result = %+v, want ok=true value='AskUI, Notify'", res)
	}
}

func TestSelectMenuOpenEndedKeepsLiteralNone(t *testing.T) {
	done := make(chan menuResult, 1)
	m := newSelectMenu(menuConfig{
		title:             "Question · sibyl",
		customTitle:       "Question · sibyl",
		customSubtitle:    "Any extra constraints?",
		noSearch:          true,
		startInCustom:     true,
		keepLiteralCustom: true,
	}, done)
	for _, r := range "none" {
		m.handleKey(key{Kind: keyRune, R: r})
	}
	if closed := m.handleKey(key{Kind: keyEnter}); !closed {
		t.Fatalf("enter should submit open-ended answer")
	}
	res := <-done
	if !res.ok || res.value != "none" {
		t.Fatalf("open-ended result = %+v, want ok=true value='none'", res)
	}
}

func TestPromptAskInLineModeMultiQuestionAndPermission(t *testing.T) {
	lines := make(chan string, 4)
	lines <- "1"
	lines <- "1, 2"
	lines <- "custom free text"
	var out bytes.Buffer

	ask := p2pwire.AskPayload{
		RequestID: "req-1",
		Kind:      p2pwire.AskKindQuestion,
		Tool:      "AskUserQuestion",
		Questions: []p2pwire.AskQuestion{
			{
				ID:       "q0",
				Header:   "Choice",
				Question: "Pick one?",
				Options:  []p2pwire.AskOption{{Label: "Alpha"}, {Label: "Beta"}},
			},
			{
				ID:          "q1",
				Header:      "Multi",
				Question:    "Pick many?",
				Options:     []p2pwire.AskOption{{Label: "One"}, {Label: "Two"}},
				MultiSelect: true,
			},
			{
				ID:       "q2",
				Header:   "Note",
				Question: "Add a note?",
			},
		},
		AllowFreeText: true,
	}
	raw, ok := promptAskInLineMode(context.Background(), lines, &out, "mirai", ask)
	if !ok {
		t.Fatalf("promptAskInLineMode failed: %q", raw)
	}
	var parsed p2pwire.QuestionAnswerPayload
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatalf("unmarshal answer: %v (raw=%q)", err, raw)
	}
	if parsed.Cancelled {
		t.Fatalf("expected non-cancelled answer")
	}
	if parsed.Answers["Pick one?"] != "Alpha" || parsed.Answers["Pick many?"] != "One, Two" || parsed.Answers["Add a note?"] != "custom free text" {
		t.Fatalf("unexpected parsed answers: %+v", parsed.Answers)
	}
}

func TestHonchoStructuredQuestionAskVerificationAndAnswer(t *testing.T) {
	w := newWorld(t)
	w.talk([]string{"persona", "sibyl"}, [2]string{"hello", "echo: hello"})
	sid := w.srv.Sessions()[0].ID
	ts := now.Unix()
	turn := "turn-q1"
	reqID := "ask-q1"
	qs := []wire.AskQuestion{{
		ID:         "q0",
		Header:     "Color",
		Question:   "Favorite color?",
		Options:    []wire.AskOption{{Label: "Blue-Green", Description: "Owner favorite"}},
		AllowOther: true,
	}}
	qText := "Favorite color?"
	qDigest := wire.QuestionsDigest(qs)
	sig := wire.Sign(w.prof.Secret, qText, wire.AskQuestionLabel(sid, turn, reqID, qText, "", p2pwire.AskKindQuestion, qDigest), ts)
	w.srv.Append(sid, "sibyl", qText, map[string]any{wire.Kind: wire.Message{
		V:             1,
		Role:          wire.RoleAsk,
		Turn:          turn,
		Request:       reqID,
		AskKind:       p2pwire.AskKindQuestion,
		Tool:          "AskUserQuestion",
		Questions:     qs,
		AllowFreeText: true,
		Deadline:      ts + 120,
		TS:            ts,
		Sig:           sig,
	}})

	if _, _, err := w.app.poll(turn); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if w.app.pendingAsk == nil || !w.app.pendingAsk.isQuestion() || w.app.pendingAsk.Request != reqID {
		t.Fatalf("expected pending question ask %q, got %+v", reqID, w.app.pendingAsk)
	}

	if err := w.app.handle("Blue-Green"); err != nil {
		t.Fatalf("handle question answer: %v", err)
	}
	if w.app.pendingAsk != nil {
		t.Fatalf("expected pendingAsk cleared after answering, got %+v", w.app.pendingAsk)
	}
	msgs, err := w.app.Honcho.Messages(context.Background(), sid)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	found := false
	for _, m := range msgs {
		meta, ok := parseMeta(m)
		if ok && meta.Role == wire.RoleAnswer && meta.Request == reqID {
			if !w.app.offeredAnswer(m, meta, msgs) {
				t.Fatalf("signed question answer failed offeredAnswer check: %q", m.Content)
			}
			if !strings.Contains(m.Content, "Blue-Green") {
				t.Fatalf("unexpected answer content: %q", m.Content)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("no RoleAnswer posted for %q", reqID)
	}
}
