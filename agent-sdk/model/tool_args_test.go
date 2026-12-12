package model

import (
	"encoding/json"
	"testing"
)

func TestToolCallArgsMatchDurableJSONEncoding(t *testing.T) {
	input := " { \"id\" : 9007199254740993, \"ratio\" : 0.12345678901234567890, \"note\" : \"<user>&\u2028\", \"nested\": { \"n\": 2 } } "
	args, err := ParseToolCallArgsRaw(input)
	if err != nil {
		t.Fatal(err)
	}
	message := NewMessage(RoleAssistant, NewToolUsePart("call-1", "Write", args))
	encoded, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	var restored Message
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if got := restored.ToolCalls()[0].Args; got != string(args) {
		t.Fatalf("tool args changed across persistence: live=%s restored=%s", args, got)
	}
	want := `{"id":9007199254740993,"ratio":0.12345678901234567890,"note":"\u003cuser\u003e\u0026\u2028","nested":{"n":2}}`
	if string(args) != want {
		t.Fatalf("canonical args = %s, want %s (retain numeric lexemes and key order)", args, want)
	}
}

func TestToolArgumentWrappersShareOneGrammar(t *testing.T) {
	fenced := "```json\n{\"n\":1}\n```"
	quoted, err := json.Marshal(fenced)
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{` {"n": 1} `, `"{\"n\": 1}"`, fenced, string(quoted)} {
		raw, err := ParseToolCallArgsRaw(input)
		if err != nil || string(raw) != `{"n":1}` {
			t.Fatalf("raw %q: %s, %v", input, raw, err)
		}
		value, err := ParseToolCallArgs(input)
		if err != nil || len(value) != 1 || value["n"] != float64(1) {
			t.Fatalf("object %q: %v, %v", input, value, err)
		}
	}
	for _, input := range []string{"", "   ", "null", `"null"`} {
		raw, err := ParseToolCallArgsRaw(input)
		if err != nil || string(raw) != "{}" {
			t.Fatalf("empty input %q: %s, %v", input, raw, err)
		}
	}
	for _, input := range []string{`""`, "```json\n\n```", "[]", "1", "true", "{", "{} {}", "{} trailing", `"[]"`} {
		if _, err := ParseToolCallArgsRaw(input); err == nil {
			t.Errorf("accepted invalid raw input %q", input)
		}
		if _, err := ParseToolCallArgs(input); err == nil {
			t.Errorf("accepted invalid input %q", input)
		}
	}
}

func TestToolPartCountsAndEscapedRawWrapper(t *testing.T) {
	external := `{"__caelis_raw_tool_input_wrapped":true,"__caelis_raw_tool_input":"preserve","extra":1}`
	escaped := `{"\u005f_caelis_raw_tool_input_wrapped":true,"__caelis_raw_tool_input":"  {invalid  "}`
	message := NewMessage(RoleAssistant,
		NewToolUsePart("a", "tool", json.RawMessage(external)),
		NewToolUsePart("b", "tool", json.RawMessage(escaped)),
		NewToolResultJSONPart("a", "tool", nil, false),
	)
	calls := message.ToolCalls()
	if message.ToolCallCount() != 2 || len(calls) != 2 || message.ToolResultCount() != 1 || len(message.ToolResults()) != 1 {
		t.Fatal("tool counts and projections disagree")
	}
	message.Parts[0].ToolUse.Input[0] = '!'
	if calls[0].Args != external || calls[1].Args != "{invalid" {
		t.Fatalf("tool inputs = %#v", calls)
	}
}
