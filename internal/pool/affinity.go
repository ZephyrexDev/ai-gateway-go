package pool

import (
	"encoding/json"
	"hash/fnv"
	"strings"
)

// AffinityKey hashes the first prefix_affinity_chars bytes of an OpenAI-style
// request body's prompt: the chat messages in order (role and text), or else
// "prompt" or "input". It returns 0 (no pinning) when affinity is off, the
// pool has a single upstream, or the body carries no prompt text.
func (p *Pool) AffinityKey(body []byte) uint64 {
	if p.affinityChars <= 0 || len(p.all) < 2 || len(body) == 0 {
		return 0
	}
	prefix := promptPrefix(body, p.affinityChars)
	if prefix == "" {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(prefix))
	if k := h.Sum64(); k != 0 {
		return k
	}
	return 1
}

type affinityBody struct {
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Prompt json.RawMessage `json:"prompt"`
	Input  json.RawMessage `json:"input"`
}

// promptPrefix returns at most limit bytes of the request's prompt text.
func promptPrefix(body []byte, limit int) string {
	var b affinityBody
	if json.Unmarshal(body, &b) != nil {
		return ""
	}
	var sb strings.Builder
	for _, m := range b.Messages {
		sb.WriteString(m.Role)
		sb.WriteByte(0)
		appendText(&sb, m.Content)
		sb.WriteByte(0)
		if sb.Len() >= limit {
			break
		}
	}
	if sb.Len() == 0 {
		appendText(&sb, b.Prompt)
	}
	if sb.Len() == 0 {
		appendText(&sb, b.Input)
	}
	s := sb.String()
	if len(s) > limit {
		s = s[:limit]
	}
	return s
}

// appendText adds the text of a JSON string, an array of strings, or an array
// of content parts ({"type":"text","text":...}); other part types are skipped.
func appendText(sb *strings.Builder, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		sb.WriteString(s)
		return
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return
	}
	for _, part := range parts {
		var ps string
		if json.Unmarshal(part, &ps) == nil {
			sb.WriteString(ps)
			continue
		}
		var tp struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(part, &tp) == nil {
			sb.WriteString(tp.Text)
		}
	}
}
