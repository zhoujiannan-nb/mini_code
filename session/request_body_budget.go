package session

import (
	"encoding/json"
	"log/slog"

	"github.com/user/mini_code/provider"
)

const (
	// DefaultRequestBodyBytes caps the serialized chat request body sent to the
	// model endpoint. Gateways and proxies commonly reject bodies ("Failed to
	// buffer the request body: length limit exceeded", 413, etc.) well before
	// the model's token window is full. 16 MiB stays under common 20-32 MiB
	// gateway limits while leaving full-resolution recent images intact.
	DefaultRequestBodyBytes  = 16 << 20
	requestBodyEnvelopeSlack = 1024
	maxBodyLimitRecoveries   = 4

	imageOffloadNote = "[image omitted to stay within the request size limit; ask the user to attach it again if needed.]"
)

var requestImageShrinkSides = []int{512, 320, 192, 128}

type bodyImageSlot struct {
	msg, part int
}

// estimatedRequestBytes returns the serialized size of the chat payload
// (messages + tool schemas) plus a small envelope slack for model/stream
// options. It is an upper-bound estimate of what the provider sends over HTTP.
func estimatedRequestBytes(messages []provider.Message, tools []provider.ToolSchema) int {
	payload := struct {
		Messages []provider.Message    `json:"messages"`
		Tools    []provider.ToolSchema `json:"tools,omitempty"`
	}{Messages: messages, Tools: tools}
	b, err := json.Marshal(payload)
	if err != nil {
		return requestBodyEnvelopeSlack
	}
	return len(b) + requestBodyEnvelopeSlack
}

func (l *AgentLoop) bodyBudget() int {
	if l != nil && l.requestBodyBudget > 0 {
		return l.requestBodyBudget
	}
	return DefaultRequestBodyBytes
}

func collectBodyImageSlots(messages []provider.Message) []bodyImageSlot {
	var slots []bodyImageSlot
	for mi := range messages {
		m := &messages[mi]
		for pi := range m.ContentParts {
			part := &m.ContentParts[pi]
			if part.Type == "image_url" && part.ImageURL != nil && part.ImageURL.URL != "" {
				slots = append(slots, bodyImageSlot{msg: mi, part: pi})
			}
		}
	}
	return slots
}

// fitImagesToBodyBudget keeps the serialized request under budget by degrading
// images oldest-first. When age is true it first applies the normal history
// aging policy (newest two full, next two warm, older small). If the body is
// still too large it shrinks images progressively further, and finally replaces
// the oldest images with a text placeholder so the request stays valid.
//
// It mutates messages in place (copy-on-write per message's ContentParts) and
// returns whether anything changed, whether the budget forced changes beyond
// normal aging, and the resulting estimated size.
func fitImagesToBodyBudget(messages []provider.Message, tools []provider.ToolSchema, budget int, age bool) (changed bool, forced bool, bytes int) {
	if age && ageHistoryImages(messages) > 0 {
		changed = true
	}
	if budget <= 0 {
		budget = DefaultRequestBodyBytes
	}
	bytes = estimatedRequestBytes(messages, tools)
	if bytes <= budget {
		return changed, false, bytes
	}
	forced = true

	// Progressively shrink images, oldest first, until the request fits.
	noteMsgs := make(map[int]bool)
	for _, side := range requestImageShrinkSides {
		if bytes <= budget {
			break
		}
		for _, slot := range collectBodyImageSlots(messages) {
			if bytes <= budget {
				break
			}
			m := &messages[slot.msg]
			part := &m.ContentParts[slot.part]
			if part.ImageURL == nil {
				continue
			}
			oldURL := part.ImageURL.URL
			newURL, _, _, ok := shrinkImageDataURL(oldURL, side)
			if !ok {
				continue
			}
			parts := cloneContentParts(m.ContentParts)
			parts[slot.part].ImageURL = &provider.ImageURL{URL: newURL}
			setContentParts(m, parts)
			if m.Role == "tool" {
				noteMsgs[slot.msg] = true
			}
			if delta := len(oldURL) - len(newURL); delta > 0 {
				bytes -= delta
			}
			changed = true
		}
	}
	for mi := range noteMsgs {
		appendImageAgeNote(&messages[mi])
	}

	// Still too large: replace the oldest images with a textual placeholder.
	if bytes > budget {
		for _, slot := range collectBodyImageSlots(messages) {
			if bytes <= budget {
				break
			}
			m := &messages[slot.msg]
			part := &m.ContentParts[slot.part]
			if part.ImageURL == nil {
				continue
			}
			oldURL := part.ImageURL.URL
			if len(oldURL) <= len(imageOffloadNote) {
				continue
			}
			parts := cloneContentParts(m.ContentParts)
			parts[slot.part] = provider.NewTextPart(imageOffloadNote)
			setContentParts(m, parts)
			bytes -= len(oldURL) - len(imageOffloadNote)
			changed = true
		}
	}

	bytes = estimatedRequestBytes(messages, tools)
	return changed, forced, bytes
}

// fitRequestBodyImageBudget is the pre-request preflight in AgentLoop.Run.
func (l *AgentLoop) fitRequestBodyImageBudget(messages []provider.Message, tools []provider.ToolSchema) (changed, forced bool, bytes int) {
	return fitImagesToBodyBudget(messages, tools, l.bodyBudget(), true)
}

// recoverFromRequestBodyLimit handles a provider that rejected the HTTP request
// body as too large (a lower gateway limit than our local estimate, for
// example). It shrinks images harder than the preflight, oldest first, and
// lets the loop retry the same request.
func (l *AgentLoop) recoverFromRequestBodyLimit(messages []provider.Message, turn int) ([]provider.Message, bool) {
	if l.bodyLimitRecoveries >= maxBodyLimitRecoveries {
		slog.Warn("provider rejected request body size; recovery attempts exhausted", "turn", turn)
		return messages, false
	}
	l.bodyLimitRecoveries++
	before := estimatedRequestBytes(messages, l.toolDefinitions)
	target := before * 2 / 3
	if b := l.bodyBudget(); target > b {
		target = b
	}
	if target <= 0 {
		target = 1
	}
	changed, _, after := fitImagesToBodyBudget(messages, l.toolDefinitions, target, false)
	if !changed || after <= 0 || after >= before {
		slog.Warn("provider rejected request body size; no further image shrink possible",
			"turn", turn, "bytes", before, "target_bytes", target)
		return messages, false
	}
	slog.Warn("provider rejected request body size; shrunk history images and retrying",
		"turn", turn, "before_bytes", before, "after_bytes", after, "target_bytes", target)
	l.emitEvent(EventCompaction, turn, map[string]any{
		"kind": "overflow-shrink", "phase": "done", "bytes": after,
	})
	return messages, true
}
