package session

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/user/mini_code/provider"
)


const (
	titleSrcMetaKey = "title_src"

	TitleSrcFallback = ""
	TitleSrcTried = "tried"
	TitleSrcModel = "model"
	TitleSrcUser = "user"

	FallbackTitleRunes = 40
	GeneratedTitleRunes = 16
	titleInputRunes = 800
	titleOutputTokens = 1024
	titleTimeout = 60 * time.Second
)

func titleRequest(goal string) provider.Message {
	return provider.Message{Role: "user", Content: "Name the request below with a short title.\n\n" +
		"The title names what the sender wants done — the concrete task or topic. " +
		"It never labels the sender's tone, mood or manners: swearing, slang and typos are noise, not the subject; " +
		"a rude push request is titled as a push request.\n" +
		"Intent over tone, examples: \"& fucker push, man!\" → 推送代码; \"妈的又构建失败了,烦死\" → 修复构建失败.\n" +
		"If no concrete task is stated, name the topic just as neutrally.\n\n" +
		"Reply with the title alone on one line: 4 to 8 CJK characters (4-8 words in Latin scripts), " +
		"written in the language of the request, plain text — no quotes, no markdown, no prefix, no trailing punctuation, no code. " +
		"Do not answer or carry out the request below.\n\n" +
		"Request:\n" + goal}
}

func sanitizeTitle(raw string) string {
	s := ""
	for _, line := range strings.Split(raw, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			s = t
			break
		}
	}
	for _, prefix := range []string{"标题:", "标题：", "Title:", "title:", "TITLE:"} {
		if strings.HasPrefix(s, prefix) {
			s = strings.TrimSpace(strings.TrimPrefix(s, prefix))
		}
	}
	if len(s) >= 4 && strings.HasPrefix(s, "**") && strings.HasSuffix(s, "**") {
		s = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(s, "**"), "**"))
	}
	s = strings.Trim(s, "`")
	s = strings.Trim(s, "\"'“”‘’「」『』《》〈〉")
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 0x20 || r == 0x7f:
			continue
		case r >= 0x200b && r <= 0x200f, r >= 0x202a && r <= 0x202e,
			r >= 0x2060 && r <= 0x2064, r >= 0x2066 && r <= 0x206f, r == 0xfeff:
			continue
		}
		b.WriteRune(r)
	}
	s = strings.Join(strings.Fields(b.String()), " ")
	s = strings.Trim(s, "*~")
	s = strings.TrimRight(s, "。.!！?？:：;；、,，")
	if r := []rune(s); len(r) > GeneratedTitleRunes {
		s = string(r[:GeneratedTitleRunes])
	}
	return strings.TrimSpace(s)
}

func firstTypedMessage(messages []provider.Message) string {
	for _, m := range messages {
		if m.Role != "user" || IsWorkerNotice(m) || IsCompactRequest(m) {
			continue
		}
		return strings.TrimSpace(m.GetText())
	}
	return ""
}

func looksLikePlaceholder(title string, messages []provider.Message) bool {
	want := firstTypedMessage(messages)
	if want == "" {
		return false
	}
	if r := []rune(want); len(r) > FallbackTitleRunes {
		want = string(r[:FallbackTitleRunes]) + "…"
	}
	return strings.TrimSpace(title) == want
}


func (m *SessionManager) SetTitlePolicy(auto bool, modelKey string) {
	m.titleMu.Lock()
	m.titleOn, m.titleModel = auto, strings.TrimSpace(modelKey)
	m.titleMu.Unlock()
}

func (m *SessionManager) TitleAuto() bool {
	m.titleMu.RLock()
	defer m.titleMu.RUnlock()
	return m.titleOn
}

func (m *SessionManager) titleClient(s *Session) *provider.ModelClient {
	m.titleMu.RLock()
	key := m.titleModel
	m.titleMu.RUnlock()
	var base *provider.ModelClient
	if key != "" {
		base = m.clientFor(key)
	}
	if base == nil {
		s.mu.Lock()
		base = s.client
		s.mu.Unlock()
	}
	return base.WithReasoning("disabled", "")
}


func (s *Session) maybeGenerateTitle(messages []provider.Message) {
	if s.manager == nil || len(messages) == 0 {
		return
	}
	if !s.manager.TitleAuto() {
		return
	}
	goal := firstTypedMessage(messages)
	if goal == "" {
		return
	}
	s.mu.Lock()
	root := s.record.ParentID == ""
	title := strings.TrimSpace(s.record.Title)
	src := metadataString(s.record, titleSrcMetaKey)
	if !root || title == "" || src == TitleSrcUser {
		s.mu.Unlock()
		return
	}
	switch src {
	case TitleSrcFallback:
		hist := append(append([]provider.Message{}, s.record.Messages...), messages...)
		if !looksLikePlaceholder(title, hist) {
			s.mu.Unlock()
			s.manager.pinTitle(s.ID())
			slog.Info("existing title kept (it was not a truncation of the first message)",
				"session", s.ID(), "title", title)
			return
		}
	case TitleSrcTried, TitleSrcModel:
	default:
		s.mu.Unlock()
		return
	}
	if s.titleGoal == goal {
		s.mu.Unlock()
		return
	}
	s.titleGoal = goal
	s.mu.Unlock()
	client := s.manager.titleClient(s)
	if client == nil {
		return
	}
	go s.manager.generateTitle(s.ID(), client, title, goal)
}

func (m *SessionManager) pinTitle(sessionID string) {
	if err := m.store.SetTitleSrc(sessionID, TitleSrcUser); err != nil {
		slog.Warn("title source not recorded", "session", sessionID, "err", err)
		return
	}
	m.mu.Lock()
	if s, ok := m.sessions[sessionID]; ok {
		s.mu.Lock()
		if s.record.Metadata == nil {
			s.record.Metadata = map[string]interface{}{}
		}
		s.record.Metadata[titleSrcMetaKey] = TitleSrcUser
		s.mu.Unlock()
	}
	m.mu.Unlock()
}

func titleQuote(goal string) string {
	if r := []rune(goal); len(r) > titleInputRunes {
		return string(r[:titleInputRunes]) + "…"
	}
	return goal
}

func (m *SessionManager) generateTitle(sessionID string, client *provider.ModelClient, fallback, goal string) {
	ctx, cancel := context.WithTimeout(context.Background(), titleTimeout)
	defer cancel()
	req := []provider.Message{titleRequest(titleQuote(goal))}
	resp, err := client.ChatStream(ctx, req, nil, nil, provider.WithMaxTokens(titleOutputTokens))
	if err != nil {
		slog.Info("title request failed (keeping the truncated title)", "session", sessionID, "err", err)
		return
	}
	if resp == nil {
		slog.Info("title request came back empty", "session", sessionID)
		return
	}
	if resp.Error != "" {
		slog.Info("title request refused by the model", "session", sessionID, "err", resp.Error)
		return
	}
	if len(resp.ToolCalls) > 0 {
		slog.Info("title request answered with a tool call instead of a title", "session", sessionID,
			"tool_calls", len(resp.ToolCalls))
		return
	}
	title := sanitizeTitle(resp.Content)
	if title == "" || title == fallback {
		return
	}
	if !m.applyGeneratedTitle(sessionID, fallback, title, goal) {
		slog.Info("generated title dropped (the session moved on)", "session", sessionID, "title", title)
		return
	}
	slog.Info("session titled by model", "session", sessionID, "title", title, "chars", len([]rune(title)))
}

func (m *SessionManager) applyGeneratedTitle(sessionID, was, title, goal string) bool {
	s, err := m.Get(sessionID)
	if err != nil || s == nil {
		return false
	}
	s.mu.Lock()
	src := metadataString(s.record, titleSrcMetaKey)
	eligible := s.titleGoal == goal && src != TitleSrcUser &&
		(src == TitleSrcModel || strings.TrimSpace(s.record.Title) == was)
	s.mu.Unlock()
	if !eligible {
		return false
	}
	if err := m.store.SetTitle(sessionID, title); err != nil {
		return false
	}
	if err := m.store.SetTitleSrc(sessionID, TitleSrcModel); err != nil {
		slog.Warn("title source not recorded", "session", sessionID, "err", err)
	}
	m.mu.Lock()
	if sess, ok := m.sessions[sessionID]; ok {
		sess.mu.Lock()
		sess.record.Title = title
		if sess.record.Metadata == nil {
			sess.record.Metadata = map[string]interface{}{}
		}
		sess.record.Metadata[titleSrcMetaKey] = TitleSrcModel
		sess.mu.Unlock()
	}
	m.mu.Unlock()
	return true
}
