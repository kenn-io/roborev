package streamfmt

import "go.kenn.io/roborev/internal/agentname"

// Decoder converts one provider stream line into neutral events.
type Decoder interface {
	Decode(line string) []Event
	Flush() []Event
}

// DecoderForAgent returns a fresh decoder selected only from agent identity.
func DecoderForAgent(agent string) Decoder {
	switch agentname.FormatOf(agent) {
	case agentname.FormatClaude:
		return &claudeDecoder{}
	case agentname.FormatGemini:
		return &geminiDecoder{}
	case agentname.FormatCodex:
		return &codexDecoder{}
	case agentname.FormatOpenCode:
		return &openCodeDecoder{}
	case agentname.FormatPi:
		return &piDecoder{}
	case agentname.FormatGrok:
		return &grokDecoder{}
	default:
		return &literalDecoder{}
	}
}

// AgentUsesJSONL reports whether the agent's live log is newline-delimited JSON.
// Literal-text agents, including ACP, are false so a running job can stream an
// unterminated tail.
func AgentUsesJSONL(agent string) bool {
	_, literal := DecoderForAgent(agent).(*literalDecoder)
	return !literal
}

type literalDecoder struct{}

func (literalDecoder) Decode(line string) []Event {
	return []Event{{Kind: EventLiteral, Text: line}}
}

func (literalDecoder) Flush() []Event { return nil }
