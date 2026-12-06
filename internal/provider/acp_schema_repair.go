package provider

import (
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/translate"
)

// Escaping stray quotes by the tool's parameters.
//
// A model writing a long document into a tool call by hand leaves some of its double quotes unescaped: a 100 KB design document holds 38-226 of them, and on 2026-12-02 every one of 27 malformed tool calls in a 2.5-hour loop failed this way ("invalid character X after object key:value pair"). Asking a model which quotes are literal costs a call per cluster (tagged-quote repair stops after 6), and asking for the whole call again costs as long as writing it.
//
// The tool's input schema settles it without a model. Where a string value ends is known from what follows it: the next parameter of the tool that has not appeared yet (`", "replace_all":`), or, for the last parameter, the end of the envelope. Every unescaped quote between a value's opening quote and that end is text, so it is escaped. The result is used only when that end is unambiguous and the repaired call has exactly the parameters the schema allows, its required ones, and values of the declared types; otherwise the existing repairs run.

// toolShape is what a tool's input schema says about its top-level parameters.
type toolShape struct {
	// types maps each parameter to its JSON Schema type, "" when the schema names none.
	types    map[string]string
	required []string
}

// answerToolShapes are the shapes of the tools the model may call in this request.
func answerToolShapes(req translate.Request) map[string]toolShape {
	names := answerToolNames(req)
	if len(names) == 0 {
		return nil
	}
	shapes := make(map[string]toolShape)
	for _, tool := range req.Config.Tools {
		if tool == nil {
			continue
		}
		for _, decl := range tool.FunctionDeclarations {
			if decl == nil {
				continue
			}
			if _, ok := names[decl.Name]; !ok {
				continue
			}
			schema, _ := decl.ParametersJsonSchema.(map[string]any)
			properties, _ := schema["properties"].(map[string]any)
			if len(properties) == 0 {
				continue
			}
			shape := toolShape{types: make(map[string]string, len(properties))}
			for name, property := range properties {
				kind, _ := property.(map[string]any)["type"].(string)
				shape.types[name] = kind
			}
			for _, name := range jsonStringList(schema["required"]) {
				shape.required = append(shape.required, name)
			}
			shapes[decl.Name] = shape
		}
	}
	return shapes
}

func jsonStringList(value any) []string {
	items, _ := value.([]any)
	var out []string
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

var (
	// schemaEnvelopeHead matches the start of an envelope with a tool_use or tool_uses field; an optional leading text must be a valid JSON string.
	schemaEnvelopeHead = regexp.MustCompile(`^\{\s*(?:"text"\s*:\s*"(?:[^"\\]|\\.)*"\s*,\s*)?"tool_uses?"\s*:\s*`)
	// schemaCallHead matches a name-first tool call object up to the opening brace of its input.
	schemaCallHead = regexp.MustCompile(`^\{\s*"name"\s*:\s*"([^"\\]+)"\s*,\s*"input"\s*:\s*\{`)
	// schemaInputFirstHead matches an input-first tool call object up to the opening brace of its input.
	schemaInputFirstHead = regexp.MustCompile(`^\{\s*"input"\s*:\s*\{`)
	// schemaToolUseTail closes an unanchored name-first single tool_use/tool_uses object. Extra trailing braces are not stripped here because without a structural anchor after input, a missing closing quote before `}}}` is indistinguishable from an extra `}`.
	schemaToolUseTail = regexp.MustCompile(`(\}\s*\}\s*\})\s*$`)
	// schemaToolUsesArrayTail closes a name-first single-element tool_uses array, optionally stripping 1-2 stray closing braces after the anchored `]}`.
	schemaToolUsesArrayTail = regexp.MustCompile(`(\}\s*\}\s*\]\s*\})\s*\}{0,2}\s*$`)
	// schemaInputFirstObjTail closes an input-first single tool_use/tool_uses object, capturing the clean tail and tool name while optionally stripping 1-2 stray closing braces.
	schemaInputFirstObjTail = regexp.MustCompile(`(\}\s*,\s*"name"\s*:\s*"([^"\\]+)"\s*\}\s*\})\s*\}{0,2}\s*$`)
	// schemaInputFirstArrayTail closes an input-first single-element tool_uses array, capturing the clean tail and tool name while optionally stripping 1-2 stray closing braces.
	schemaInputFirstArrayTail = regexp.MustCompile(`(\}\s*,\s*"name"\s*:\s*"([^"\\]+)"\s*\}\s*\]\s*\})\s*\}{0,2}\s*$`)
	// schemaNextCall detects another call object inside a tool_uses array (or unescaped embedded call JSON) without filtering by known schemas, so a multi-call array is never swallowed into one call and a single Write embedding call JSON is never split.
	schemaNextCall = regexp.MustCompile(`\}\s*,\s*\{\s*"(?:name|input)"\s*:`)
	// schemaNextEnvelope detects a second top-level envelope so concatenated envelopes are never merged into the first call's string argument.
	schemaNextEnvelope = regexp.MustCompile(`\}\s*\{\s*"(?:tool_uses?|text)"\s*:`)
	// schemaKey is a parameter name and its colon.
	schemaKey = regexp.MustCompile(`^"([^"\\]+)"\s*:\s*`)
)

// hasUnescapedMatch reports whether pat matches in s at a position whose first double quote is unescaped in s.
func hasUnescapedMatch(s string, pat *regexp.Regexp) bool {
	for _, match := range pat.FindAllStringIndex(s, -1) {
		rel := strings.IndexByte(s[match[0]:match[1]], '"')
		if rel >= 0 && isUnescapedQuote(s, match[0]+rel) {
			return true
		}
	}
	return false
}

// escapeStrayQuotesBySchema returns rawAnswer with the stray quotes in its single tool call escaped (accepting "tool_use":{...}, "tool_uses":{...}, and single-element "tool_uses":[{...}], with either "name" or "input" first), and how many it escaped. ok is false, with the reason, when the answer is not one such call or the ends of its values are not certain.
func escapeStrayQuotesBySchema(rawAnswer string, malformed *malformedToolUseError, shapes map[string]toolShape) (patched string, escaped int, reason string, ok bool) {
	if malformed == nil || malformed.afterProse || errors.Is(malformed.cause, io.ErrUnexpectedEOF) {
		return "", 0, "not a complete tool call", false
	}
	clean := strings.TrimSpace(stripCodeFence(rawAnswer))
	envHead := schemaEnvelopeHead.FindStringIndex(clean)
	if envHead == nil {
		return "", 0, "envelope head mismatch", false
	}
	callStart := envHead[1]
	inArray := false
	if callStart < len(clean) && clean[callStart] == '[' {
		inArray = true
		callStart++
		for callStart < len(clean) && unicode.IsSpace(rune(clean[callStart])) {
			callStart++
		}
	}
	var name string
	var bodyStart int
	var body, cleanTail string
	if callHead := schemaCallHead.FindStringSubmatchIndex(clean[callStart:]); callHead != nil {
		name = clean[callStart+callHead[2] : callStart+callHead[3]]
		bodyStart = callStart + callHead[1]
		tailPat := schemaToolUseTail
		if inArray {
			tailPat = schemaToolUsesArrayTail
		}
		tail := tailPat.FindStringSubmatchIndex(clean[bodyStart:])
		if tail == nil {
			return "", 0, "envelope tail mismatch", false
		}
		body = clean[bodyStart : bodyStart+tail[0]]
		cleanTail = clean[bodyStart+tail[2] : bodyStart+tail[3]]
	} else if inputHead := schemaInputFirstHead.FindStringIndex(clean[callStart:]); inputHead != nil {
		bodyStart = callStart + inputHead[1]
		tailPat := schemaInputFirstObjTail
		if inArray {
			tailPat = schemaInputFirstArrayTail
		}
		tail := tailPat.FindStringSubmatchIndex(clean[bodyStart:])
		if tail == nil {
			return "", 0, "envelope tail mismatch", false
		}
		name = clean[bodyStart+tail[4] : bodyStart+tail[5]]
		body = clean[bodyStart : bodyStart+tail[0]]
		cleanTail = clean[bodyStart+tail[2] : bodyStart+tail[3]]
	} else {
		return "", 0, "call head mismatch", false
	}
	if hasUnescapedMatch(body, schemaNextEnvelope) {
		return "", 0, "multiple envelopes", false
	}
	if inArray && hasUnescapedMatch(body, schemaNextCall) {
		return "", 0, "multiple tool calls in tool_uses", false
	}
	shape, known := shapes[name]
	if !known {
		return "", 0, "tool has no parameter schema", false
	}
	var out strings.Builder
	out.WriteString(clean[:bodyStart])
	var seen []string
	pos := 0
	skipSpace := func() {
		for pos < len(body) && unicode.IsSpace(rune(body[pos])) {
			out.WriteByte(body[pos])
			pos++
		}
	}
	for {
		skipSpace()
		if pos == len(body) {
			break
		}
		if len(seen) > 0 {
			if body[pos] != ',' {
				return "", 0, "unexpected text between parameters", false
			}
			out.WriteByte(',')
			pos++
			skipSpace()
		}
		key := schemaKey.FindStringSubmatchIndex(body[pos:])
		if key == nil {
			return "", 0, "parameter name expected", false
		}
		param := body[pos+key[2] : pos+key[3]]
		if _, declared := shape.types[param]; !declared || slices.Contains(seen, param) {
			return "", 0, "parameter not in the schema or repeated", false
		}
		seen = append(seen, param)
		out.WriteString(body[pos : pos+key[1]])
		pos += key[1]
		if pos == len(body) {
			return "", 0, "parameter without a value", false
		}
		if body[pos] != '"' {
			// Not a string: it must already be valid JSON.
			decoder := json.NewDecoder(strings.NewReader(body[pos:]))
			var value json.RawMessage
			if err := decoder.Decode(&value); err != nil {
				return "", 0, "non-string value is not valid JSON", false
			}
			n := int(decoder.InputOffset())
			out.WriteString(body[pos : pos+n])
			pos += n
			continue
		}
		start := pos + 1
		end, endReason := stringValueEnd(body, start, shape, seen)
		if end < 0 {
			return "", 0, endReason, false
		}
		value, n := escapeUnescapedQuotes(body[start:end])
		escaped += n
		out.WriteByte('"')
		out.WriteString(value)
		out.WriteByte('"')
		pos = end + 1
	}
	if escaped == 0 {
		return "", 0, "no stray quote found", false
	}
	out.WriteString(cleanTail)
	patched = out.String()
	if reason := checkRepairedCall(patched, name, shape, seen); reason != "" {
		return "", 0, reason, false
	}
	return patched, escaped, "", true
}

// stringValueEnd returns the index in body of the quote that ends the string value starting at start: the first one followed by a parameter of the tool not seen yet (`", "replace_all":`), or, when none follows, the last quote of body. It returns -1 and the reason when the end is not certain: when such a parameter follows twice (one of the two is text), or when the value could end either way. A command ending the call that holds the text `","description":"` reads as a shorter command plus a description just as well, and running the wrong command is worse than any repair failing.
func stringValueEnd(body string, start int, shape toolShape, seen []string) (int, string) {
	rest := body[start:]
	end := -1
	for param := range shape.types {
		if slices.Contains(seen, param) {
			continue
		}
		next := regexp.MustCompile(`"\s*,\s*"` + regexp.QuoteMeta(param) + `"\s*:`)
		var at []int
		for _, match := range next.FindAllStringIndex(rest, -1) {
			if isUnescapedQuote(rest, match[0]) {
				at = append(at, match[0])
			}
		}
		if len(at) > 1 {
			return -1, "a parameter follows twice"
		}
		if len(at) == 1 && (end < 0 || at[0] < end) {
			end = at[0]
		}
	}
	trimmed := strings.TrimRightFunc(rest, unicode.IsSpace)
	endsBody := trimmed != "" && trimmed[len(trimmed)-1] == '"' && isUnescapedQuote(trimmed, len(trimmed)-1)
	switch {
	case end >= 0:
		if endsBody && hasAll(seen, shape.required) {
			return -1, "the value could also be the last one"
		}
		return start + end, ""
	case !endsBody:
		return -1, "the last value does not end with a quote"
	}
	return start + len(trimmed) - 1, ""
}

func hasAll(seen, required []string) bool {
	for _, param := range required {
		if !slices.Contains(seen, param) {
			return false
		}
	}
	return true
}

// escapeUnescapedQuotes puts a backslash before every double quote in s that has none.
func escapeUnescapedQuotes(s string) (string, int) {
	var out strings.Builder
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '"' && isUnescapedQuote(s, i) {
			out.WriteByte('\\')
			n++
		}
		out.WriteByte(s[i])
	}
	return out.String(), n
}

// checkRepairedCall returns why patched is not a valid call of the tool with exactly the parameters seen, or "".
func checkRepairedCall(patched, name string, shape toolShape, seen []string) string {
	parts, detail, err := parseAnswerDetail(patched)
	if err != nil || !detail.exact || detail.extraBraces > 0 {
		return "still not valid JSON"
	}
	var call *genai.FunctionCall
	for _, part := range parts {
		if part.FunctionCall != nil {
			if call != nil {
				return "more than one call"
			}
			call = part.FunctionCall
		}
	}
	if call == nil || call.Name != name || len(call.Args) != len(seen) {
		return "the call changed shape"
	}
	for _, param := range shape.required {
		if _, ok := call.Args[param]; !ok {
			return "a required parameter is missing"
		}
	}
	for param, value := range call.Args {
		if !jsonTypeMatches(shape.types[param], value) {
			return "a value has the wrong type"
		}
	}
	return ""
}

func jsonTypeMatches(kind string, value any) bool {
	switch kind {
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "number", "integer":
		_, ok := value.(float64)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "object":
		_, ok := value.(map[string]any)
		return ok
	}
	return true
}
