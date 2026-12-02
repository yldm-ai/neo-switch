package provider

import (
	"context"
	"errors"
	"strings"
	"testing"

	"google.golang.org/genai"
)

var schemaShapes = map[string]toolShape{
	"Write": {types: map[string]string{"file_path": "string", "content": "string"}, required: []string{"file_path", "content"}},
	"Edit":  {types: map[string]string{"file_path": "string", "old_string": "string", "new_string": "string", "replace_all": "boolean"}, required: []string{"file_path", "old_string", "new_string"}},
	"Bash":  {types: map[string]string{"command": "string", "description": "string", "timeout": "number"}, required: []string{"command"}},
}

var malformedCall = &malformedToolUseError{cause: errors.New("invalid character 'a' after object key:value pair")}

func schemaRepairArgs(t *testing.T, raw string) map[string]any {
	t.Helper()
	patched, _, reason, ok := escapeStrayQuotesBySchema(raw, malformedCall, schemaShapes)
	if !ok {
		t.Fatalf("not repaired: %s", reason)
	}
	parts, exact, err := parseAnswer(patched)
	if err != nil || !exact {
		t.Fatalf("parseAnswer: parts=%#v exact=%v err=%v", parts, exact, err)
	}
	for _, part := range parts {
		if part.FunctionCall != nil {
			return part.FunctionCall.Args
		}
	}
	t.Fatalf("no call in %#v", parts)
	return nil
}

// A 100 KB document with stray quotes all through it, a raw newline and a regular expression's backslash is repaired whole, with every quote kept as text.
func TestSchemaRepairLongWriteContent(t *testing.T) {
	var doc strings.Builder
	for i := 0; i < 400; i++ {
		doc.WriteString(`section "名称" uses \. and says "quoted words", plus \"kept\" ` + strings.Repeat("x", 200) + "\n")
	}
	content := doc.String()
	raw := `{"tool_use":{"name":"Write","input":{"file_path":"docs/M01.md","content":"` + content + `"}}}`
	args := schemaRepairArgs(t, raw)
	want := strings.ReplaceAll(content, `\"kept\"`, `"kept"`)
	if args["file_path"] != "docs/M01.md" || args["content"] != want {
		t.Fatalf("content changed: got %d bytes, want %d", len(args["content"].(string)), len(want))
	}
}

// The value before another parameter ends at that parameter, and values may come in any order.
func TestSchemaRepairEditAndOrder(t *testing.T) {
	args := schemaRepairArgs(t, `{"text":"Fixing it.","tool_use":{"name":"Edit","input":{"old_string":"say "hi"","new_string":"say "bye"","file_path":"a.go","replace_all":true}}}`)
	if args["old_string"] != `say "hi"` || args["new_string"] != `say "bye"` || args["file_path"] != "a.go" || args["replace_all"] != true {
		t.Fatalf("args=%#v", args)
	}
	args = schemaRepairArgs(t, `{"tool_use":{"name":"Write","input":{"content":"a "b" c","file_path":"x.md"}}}`)
	if args["content"] != `a "b" c` || args["file_path"] != "x.md" {
		t.Fatalf("args=%#v", args)
	}
}

// Whenever the end of a value is not certain, nothing is repaired: running a wrong command or writing a wrong file is worse than any repair failing.
func TestSchemaRepairRefusesUncertainEnds(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"command could end the call", `{"tool_use":{"name":"Bash","input":{"command":"echo "{","description":"x"}" > f"}}}`},
		{"next parameter appears twice", `{"tool_use":{"name":"Write","input":{"content":"see ","file_path":"y" "here","file_path":"x.md"}}}`},
		{"unknown parameter", `{"tool_use":{"name":"Write","input":{"path":"x.md","content":"a "b" c"}}}`},
		{"required parameter missing", `{"tool_use":{"name":"Edit","input":{"file_path":"a.go","old_string":"say "hi""}}}`},
		{"wrong type", `{"tool_use":{"name":"Edit","input":{"file_path":"a.go","old_string":"a "b"","new_string":"c","replace_all":"yes"}}}`},
		{"tool without schema", `{"tool_use":{"name":"Read","input":{"file_path":"a "b""}}}`},
		{"several calls", `{"tool_uses":[{"name":"Write","input":{"file_path":"x.md","content":"a "b" c"}}]}`},
		{"cut off", `{"tool_use":{"name":"Write","input":{"file_path":"x.md","content":"a "b" c`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if patched, _, _, ok := escapeStrayQuotesBySchema(tc.raw, malformedCall, schemaShapes); ok {
				t.Fatalf("repaired to %s", patched)
			}
		})
	}
}

// End to end: a large Write whose model repairs would fail is repaired by its schema, so the call keeps the model's own content.
func TestACPSchemaRepairAvoidsModelRepair(t *testing.T) {
	a := newFakeACP(t, "tool-malformed-large-unfixable")
	req := textRequest("write huge doc")
	req.Config = &genai.GenerateContentConfig{Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{{
		Name: "Write",
		ParametersJsonSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"file_path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}},
			"required":   []any{"file_path", "content"},
		},
	}}}}}
	resp, err := a.Generate(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	call := resp.Candidates[0].Content.Parts[0].FunctionCall
	if call == nil || call.Args["file_path"] != "doc.md" || !strings.Contains(call.Args["content"].(string), `run /plan with "alpha" here`) {
		t.Fatalf("call=%#v, want the original call with its quotes escaped", call)
	}
}
