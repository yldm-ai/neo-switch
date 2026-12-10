package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"
	"google.golang.org/genai"

	"github.com/yldm-ai/neo-switch/internal/anthropic"
	"github.com/yldm-ai/neo-switch/internal/translate"
)

// historyAnswer is the fake's answer in history mode.
type historyAnswer struct {
	session string
	prompts int
	bytes   int
}

func parseHistoryAnswer(t *testing.T, text string) historyAnswer {
	t.Helper()
	var h historyAnswer
	if _, err := fmt.Sscanf(text, "%s %d %d", &h.session, &h.prompts, &h.bytes); err != nil {
		t.Fatalf("unexpected answer %q", text)
	}
	return h
}

// continueWith is the next request of conv as Claude Code sends it: the answer echoed as a model turn, then a new user message.
func continueWith(req translate.Request, answer, next string) translate.Request {
	contents := append(append([]*genai.Content{}, req.Contents...),
		genai.NewContentFromText(answer, genai.RoleModel),
		genai.NewContentFromText(next, genai.RoleUser))
	return translate.Request{Contents: contents, Config: req.Config}
}

func toolsRequest(text string, tools ...string) translate.Request {
	req := textRequest(text)
	var declarations []*genai.FunctionDeclaration
	for _, name := range tools {
		declarations = append(declarations, &genai.FunctionDeclaration{Name: name, Description: strings.Repeat("d", 200)})
	}
	req.Config = &genai.GenerateContentConfig{
		SystemInstruction: genai.NewContentFromText("You are Claude Code.", genai.RoleUser),
		Tools:             []*genai.Tool{{FunctionDeclarations: declarations}},
	}
	return req
}

func TestACPContinuesTheSessionOfItsConversation(t *testing.T) {
	a := newFakeACP(t, "history")
	first := toolsRequest(strings.Repeat("long context ", 2000), "Read", "Bash")
	resp, err := a.Generate(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	answer1 := generatedText(t, resp)
	h1 := parseHistoryAnswer(t, answer1)

	second := continueWith(first, answer1, "and now?")
	resp, err = a.Generate(context.Background(), second)
	if err != nil {
		t.Fatal(err)
	}
	answer2 := generatedText(t, resp)
	h2 := parseHistoryAnswer(t, answer2)
	if h2.session != h1.session || h2.prompts != 2 {
		t.Fatalf("second request did not continue the session: %+v after %+v", h2, h1)
	}
	if h2.bytes >= h1.bytes/4 {
		t.Fatalf("a continued session must read only what is new: %d bytes after %d", h2.bytes, h1.bytes)
	}

	// New tools reach the session as an update rather than a new session.
	third := continueWith(second, answer2, "with another tool")
	third.Config = toolsRequest("", "Read", "Bash", "Grep").Config
	resp, err = a.Generate(context.Background(), third)
	if err != nil {
		t.Fatal(err)
	}
	if h3 := parseHistoryAnswer(t, generatedText(t, resp)); h3.session != h1.session || h3.prompts != 3 {
		t.Fatalf("a tool change must not start a new session: %+v", h3)
	}

	// A conversation whose last answer differs from what the session holds, as after an edit or a rewind, gets a new session.
	diverged := continueWith(first, "something else", "and now?")
	resp, err = a.Generate(context.Background(), diverged)
	if err != nil {
		t.Fatal(err)
	}
	if h := parseHistoryAnswer(t, generatedText(t, resp)); h.session == h1.session || h.prompts != 1 {
		t.Fatalf("a different conversation reused the session: %+v", h)
	}
}

func TestACPSplitsAConversationTooLongForOnePrompt(t *testing.T) {
	a := newFakeACP(t, "history")
	// Multibyte text, so that a split in the middle of a character would show.
	req := toolsRequest(strings.Repeat("长对话 line\n", 30_000), "Read")
	resp, err := a.Generate(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	answer := generatedText(t, resp)
	h := parseHistoryAnswer(t, answer)
	if h.prompts < 3 {
		t.Fatalf("a %d-byte conversation must arrive in several prompts, got %+v", 30_000*len("长对话 line\n"), h)
	}
	// The split session continues like any other.
	resp, err = a.Generate(context.Background(), continueWith(req, answer, "next"))
	if err != nil {
		t.Fatal(err)
	}
	if next := parseHistoryAnswer(t, generatedText(t, resp)); next.session != h.session || next.prompts != h.prompts+1 {
		t.Fatalf("the split session was not continued: %+v after %+v", next, h)
	}
}

func TestACPSplitsALongNewMessageInAContinuedSession(t *testing.T) {
	a := newFakeACP(t, "history")
	first := textRequest("hi")
	resp, err := a.Generate(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	answer := generatedText(t, resp)
	h1 := parseHistoryAnswer(t, answer)
	// Several large tool results in one message, as parallel reads return them.
	resp, err = a.Generate(context.Background(), continueWith(first, answer, strings.Repeat("result line\n", 40_000)))
	if err != nil {
		t.Fatal(err)
	}
	if h2 := parseHistoryAnswer(t, generatedText(t, resp)); h2.session != h1.session || h2.prompts < 3 {
		t.Fatalf("a long new message must be split within the session: %+v after %+v", h2, h1)
	}
}

func TestACPDoesNotContinueAnAnswerClaudeCodeDidNotGet(t *testing.T) {
	a := newFakeACP(t, "history")
	req := textRequest("hi")
	var text strings.Builder
	for chunk, err := range a.Stream(context.Background(), req) {
		if err != nil {
			t.Fatal(err)
		}
		if chunk.Candidates[0].FinishReason != "" {
			// Claude Code went away before it took the final chunk.
			break
		}
		for _, part := range chunk.Candidates[0].Content.Parts {
			text.WriteString(part.Text)
		}
	}
	h1 := parseHistoryAnswer(t, text.String())
	resp, err := a.Generate(context.Background(), continueWith(req, text.String(), "next"))
	if err != nil {
		t.Fatal(err)
	}
	if h2 := parseHistoryAnswer(t, generatedText(t, resp)); h2.session == h1.session {
		t.Fatalf("a session whose answer was not delivered was continued: %+v", h2)
	}
}

func TestACPStreamedAnswerContinuesItsSession(t *testing.T) {
	a := newFakeACP(t, "history")
	req := textRequest("hi")
	var text strings.Builder
	for _, chunk := range collectStream(t, a, req) {
		for _, part := range chunk.Candidates[0].Content.Parts {
			text.WriteString(part.Text)
		}
	}
	h1 := parseHistoryAnswer(t, text.String())
	resp, err := a.Generate(context.Background(), continueWith(req, text.String(), "next"))
	if err != nil {
		t.Fatal(err)
	}
	if h2 := parseHistoryAnswer(t, generatedText(t, resp)); h2.session != h1.session {
		t.Fatalf("a delivered streamed answer did not continue its session: %+v after %+v", h2, h1)
	}
}

// A tool call NeoSwitch returns reaches Claude Code as a tool_use block, and comes back translated from Claude Code's copy. Both must identify the same conversation, or no session would ever be continued after a tool call.
func TestHistoryKeySurvivesTheRoundTripThroughClaudeCode(t *testing.T) {
	parts, exact, err := parseAnswer(`{"text":"Reading it.","tool_use":{"name":"Read","input":{"file_path":"/tmp/a","limit":200,"opts":{"b":1,"a":[1,2]}}}}`)
	if err != nil || !exact {
		t.Fatalf("parse: %v exact=%v", err, exact)
	}
	blocks, err := translate.Blocks(parts)
	if err != nil {
		t.Fatal(err)
	}
	var toolID string
	for _, block := range blocks {
		if block.Type == "tool_use" {
			toolID = block.ID
		}
	}
	assistant, _ := json.Marshal(blocks)
	user, _ := json.Marshal([]map[string]any{{"type": "tool_result", "tool_use_id": toolID, "content": "file body"}})
	echoed, err := translate.ToGemini(anthropic.MessagesRequest{Messages: []anthropic.Message{
		{Role: "user", Content: json.RawMessage(`"read /tmp/a"`)},
		{Role: "assistant", Content: assistant},
		{Role: "user", Content: user},
	}})
	if err != nil {
		t.Fatal(err)
	}
	original := []*genai.Content{genai.NewContentFromText("read /tmp/a", genai.RoleUser), {Role: genai.RoleModel, Parts: parts}}
	if historyKey(echoed.Contents[:2]) != historyKey(original) {
		t.Fatal("the echoed conversation does not match the one the session holds")
	}
	other, _, _ := parseAnswer(`{"text":"Reading it.","tool_use":{"name":"Read","input":{"file_path":"/tmp/a","limit":200,"opts":{"b":1,"a":[1,2]}}}}`)
	if historyKey([]*genai.Content{original[0], {Role: genai.RoleModel, Parts: other}}) == historyKey(original) {
		t.Fatal("two separate tool calls must not identify the same conversation")
	}
}

func TestHistoryKeySurvivesParallelToolCallsRoundTripThroughClaudeCode(t *testing.T) {
	parts, exact, err := parseAnswer(`{"text":"Reading both.","tool_uses":[{"name":"Read","input":{"file_path":"/tmp/a"}},{"name":"Read","input":{"file_path":"/tmp/b"}}]}`)
	if err != nil || !exact {
		t.Fatalf("parse: %v exact=%v", err, exact)
	}
	blocks, err := translate.Blocks(parts)
	if err != nil {
		t.Fatal(err)
	}
	var toolIDs []string
	for _, block := range blocks {
		if block.Type == "tool_use" {
			toolIDs = append(toolIDs, block.ID)
		}
	}
	if len(toolIDs) != 2 || toolIDs[0] == toolIDs[1] {
		t.Fatalf("expected 2 distinct tool_use IDs, got %v", toolIDs)
	}
	assistant, _ := json.Marshal(blocks)
	// Return results out of order to verify translate.ToGemini reorders them cleanly.
	user, _ := json.Marshal([]map[string]any{
		{"type": "tool_result", "tool_use_id": toolIDs[1], "content": "body b"},
		{"type": "tool_result", "tool_use_id": toolIDs[0], "content": "body a"},
	})
	echoed, err := translate.ToGemini(anthropic.MessagesRequest{Messages: []anthropic.Message{
		{Role: "user", Content: json.RawMessage(`"read both"`)},
		{Role: "assistant", Content: assistant},
		{Role: "user", Content: user},
	}})
	if err != nil {
		t.Fatal(err)
	}
	original := []*genai.Content{genai.NewContentFromText("read both", genai.RoleUser), {Role: genai.RoleModel, Parts: parts}}
	if historyKey(echoed.Contents[:2]) != historyKey(original) {
		t.Fatal("parallel tool_uses conversation did not match the session key after round-trip")
	}
}

func TestACPPromptsStayWithinWhatAgyReads(t *testing.T) {
	pieces := []acpPiece{
		{text: "System instructions:\n" + strings.Repeat("s", 40_000)},
		{text: "USER:\n" + strings.Repeat("ü line\n", 60_000)},
		{text: "MODEL:\nshort\n\n"},
		{text: "USER:\n" + strings.Repeat("x", 200_000), images: []acp.ContentBlock{acp.ImageBlock("aGk=", "image/png")}},
	}
	prompts := acpPrompts(pieces, acpAnswerInstructions, "")
	if len(prompts) < 3 {
		t.Fatalf("expected several prompts, got %d", len(prompts))
	}
	var body strings.Builder
	images := 0
	for i, prompt := range prompts {
		if len(prompt.text) > acpPromptBudget {
			t.Fatalf("prompt %d is %d bytes", i, len(prompt.text))
		}
		if !utf8.ValidString(prompt.text) {
			t.Fatalf("prompt %d splits a character", i)
		}
		last := i == len(prompts)-1
		if strings.HasPrefix(prompt.text, acpAnswerInstructions) != last {
			t.Fatalf("prompt %d: only the last prompt asks for the answer", i)
		}
		if !last && !strings.Contains(prompt.text, `reply with exactly {"text":"ok"}`) {
			t.Fatalf("prompt %d does not ask to wait", i)
		}
		_, rest, _ := strings.Cut(prompt.text, "\n\n")
		if last {
			rest = strings.TrimPrefix(prompt.text, acpAnswerInstructions)
			_, rest, _ = strings.Cut(rest, "\n\n")
		}
		body.WriteString(rest)
		images += len(prompt.images)
	}
	var want strings.Builder
	for _, piece := range pieces {
		want.WriteString(piece.text)
	}
	if body.String() != want.String() {
		t.Fatal("the prompts do not carry the conversation exactly once, in order")
	}
	if images != 1 || len(prompts[len(prompts)-1].images) != 1 {
		t.Fatal("the image must travel with the end of its message")
	}
	if one := acpPrompts(pieces[2:3], acpAnswerInstructions, ""); len(one) != 1 || one[0].text != acpAnswerInstructions+pieces[2].text {
		t.Fatalf("a short conversation must be one prompt: %#v", one)
	}
	if pinned := acpPrompts(pieces[2:3], "", ""); len(pinned) != 1 || pinned[0].text != pieces[2].text {
		t.Fatalf("pinned system prompt must omit inline instructions: %#v", pinned)
	}
}

func TestParseAnswerWithSeveralObjects(t *testing.T) {
	for _, tc := range []struct {
		name, raw, text, tool string
	}{
		{"same tool call twice", `{"tool_use":{"name":"Read","input":{"file_path":"a","limit":2}}}` + "\n\n" + `{"tool_use":{"name":"Read","input":{"limit":2,"file_path":"a"}}}`, "", "Read"},
		{"a different second call is not run", `{"tool_use":{"name":"Read","input":{}}}{"tool_use":{"name":"Bash","input":{"command":"rm -rf /"}}}`, "", "Read"},
		{"text and tool call in two objects", `{"text":"Reading."}` + "\n" + `{"tool_use":{"name":"Read","input":{}}}`, "Reading.", "Read"},
		{"prose after the object", `{"text":"done"} I hope this helps.`, "done", ""},
		{"same text twice", `{"text":"hi"}{"text":"hi"}`, "hi", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts, exact, err := parseAnswer(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			if exact {
				t.Fatal("an answer of more than one object is not exact")
			}
			var text, tool string
			calls := 0
			for _, part := range parts {
				text += part.Text
				if part.FunctionCall != nil {
					tool = part.FunctionCall.Name
					calls++
				}
			}
			if text != tc.text || tool != tc.tool || calls > 1 {
				t.Fatalf("got text %q, tool %q (%d calls)", text, tool, calls)
			}
		})
	}
	if _, exact, _ := parseAnswer(`{"text":"hi"}`); !exact {
		t.Fatal("one object is exact")
	}
	if parts, exact, _ := parseAnswer("Just text."); exact || parts[0].Text != "Just text." {
		t.Fatal("plain text passes through and is not exact")
	}
}

func TestACPRefusalsReachClaudeCodeWithTheirReason(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want func(error) (string, bool)
		has  []string
	}{
		{"quota", func(err error) (string, bool) {
			var e *translate.UnavailableError
			if !errors.As(err, &e) {
				return "", false
			}
			return e.Message, true
		}, []string{"used up its Antigravity quota for " + DefaultModel, "Your quota resets in 4h.", "/neoswitch:off"}},
		{"rate-limit", func(err error) (string, bool) {
			var e *translate.RateLimitError
			if !errors.As(err, &e) {
				return "", false
			}
			return e.Message, true
		}, []string{"limiting how many requests", "RESOURCE_EXHAUSTED"}},
		{"too-long", func(err error) (string, bool) {
			var e *translate.UnavailableError
			if !errors.As(err, &e) {
				return "", false
			}
			return e.Message, true
		}, []string{"prompt is too long", "/compact"}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			a := newFakeACP(t, tc.mode)
			_, err := a.Generate(context.Background(), textRequest("hi"))
			message, ok := tc.want(err)
			if !ok {
				t.Fatalf("unexpected error %T %v", err, err)
			}
			for _, want := range tc.has {
				if !strings.Contains(message, want) {
					t.Fatalf("message %q lacks %q", message, want)
				}
			}
			if strings.ContainsAny(message, "{}") || strings.Contains(message, "-32") {
				t.Fatalf("message %q leaks protocol details", message)
			}
		})
	}
}

func from(req translate.Request, class, kind string) translate.Request {
	req.Origin = translate.Origin{Session: "cc1", Class: class, Kind: kind}
	return req
}

func historyOf(t *testing.T, a *AntigravityACP, req translate.Request) (historyAnswer, string) {
	t.Helper()
	resp, err := a.Generate(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	text := generatedText(t, resp)
	return parseHistoryAnswer(t, text), text
}

// Claude Code's background requests at the end of a turn carry the main thread's history. They must not take the main thread's session, or the next message would read the whole conversation again.
func TestACPBackgroundRequestsLeaveTheMainSessionAlone(t *testing.T) {
	a := newFakeACP(t, "history")
	r1 := from(toolsRequest(strings.Repeat("context ", 3000), "Read"), "main", "main")
	h1, a1 := historyOf(t, a, r1)

	suggestion := from(continueWith(r1, a1, "[suggest the next prompt]"), "auxiliary", "followup-generation")
	hs1, as1 := historyOf(t, a, suggestion)
	if hs1.session == h1.session {
		t.Fatal("a background request took the main thread's session")
	}

	r2 := from(continueWith(r1, a1, "next message"), "main", "main")
	h2, a2 := historyOf(t, a, r2)
	if h2.session != h1.session || h2.prompts != 2 {
		t.Fatalf("the main thread lost its session: %+v after %+v", h2, h1)
	}

	// A turn later, the background session reads only what the main thread did since.
	_ = as1
	suggestion2 := from(continueWith(r2, a2, "[suggest the next prompt]"), "auxiliary", "followup-generation")
	hs2, _ := historyOf(t, a, suggestion2)
	if hs2.session != hs1.session || hs2.prompts != 2 {
		t.Fatalf("the background session was not continued from the main history: %+v after %+v", hs2, hs1)
	}
	if hs2.bytes >= hs1.bytes/4 {
		t.Fatalf("the background session read %d bytes after %d; it holds most of the history", hs2.bytes, hs1.bytes)
	}

	// Another kind of background request keeps a session of its own.
	memory := from(continueWith(r2, a2, "[extract memories]"), "auxiliary", "summary-extraction")
	if hm, _ := historyOf(t, a, memory); hm.session == hs1.session || hm.session == h1.session {
		t.Fatalf("a different kind of background request took another sender's session: %+v", hm)
	}
}

func TestACPCompactionReadsTheMainSessionAndEndsIt(t *testing.T) {
	a := newFakeACP(t, "history")
	r1 := from(toolsRequest(strings.Repeat("context ", 3000), "Read"), "main", "main")
	h1, a1 := historyOf(t, a, r1)
	compaction := from(continueWith(r1, a1, "Summarize the conversation."), "compaction", "")
	if hc, _ := historyOf(t, a, compaction); hc.session != h1.session || hc.prompts != 2 {
		t.Fatalf("compaction did not continue the main session: %+v after %+v", hc, h1)
	}
	a.conn.mu.Lock()
	defer a.conn.mu.Unlock()
	for _, idle := range a.conn.idle {
		if string(idle.id) == h1.session {
			t.Fatal("the session a compaction used must be closed")
		}
	}
}

func TestACPSubagentKeepsItsOwnSession(t *testing.T) {
	a := newFakeACP(t, "history")
	task := textRequest("explore the repo")
	task.Origin = translate.Origin{Session: "cc1", Class: "subagent", Agent: "agent-7"}
	h1, a1 := historyOf(t, a, task)
	// Another agent with the same history, as parallel agents given the same task have, starts its own session.
	other := continueWith(task, a1, "tool result")
	other.Origin = translate.Origin{Session: "cc1", Class: "subagent", Agent: "agent-8"}
	if h3, _ := historyOf(t, a, other); h3.session == h1.session {
		t.Fatal("one agent took another agent's session")
	}
	next := continueWith(task, a1, "tool result")
	next.Origin = task.Origin
	if h2, _ := historyOf(t, a, next); h2.session != h1.session {
		t.Fatalf("the subagent did not continue its session: %+v after %+v", h2, h1)
	}
}

func TestEvictionClosesMainThreadSessionsLast(t *testing.T) {
	now := time.Now()
	idle := []*acpSession{
		{id: "main-old", main: true, idleSince: now.Add(-time.Hour)},
		{id: "bg-new", idleSince: now},
		{id: "bg-old", idleSince: now.Add(-time.Minute)},
	}
	if got := idle[evictionChoice(idle)].id; got != "bg-old" {
		t.Fatalf("evicted %s", got)
	}
	if got := idle[evictionChoice(idle[:1])].id; got != "main-old" {
		t.Fatalf("evicted %s", got)
	}
}

func TestACPSessionTTLAndTouchMain(t *testing.T) {
	now := time.Now()
	c := &acpConn{
		idle: []*acpSession{
			// Subagent with branch still expires at acpIdleTimeout (30m), NOT 2h.
			{id: "sub-35m", owner: "cc1\x00agent\x00a1", ccSession: "cc1", branch: "k1", model: "m1", idleSince: now.Add(-35 * time.Minute)},
			// Main and auxiliary survive 45m (< 2h).
			{id: "main-45m", owner: "cc1\x00main", ccSession: "cc1", main: true, model: "m1", idleSince: now.Add(-45 * time.Minute)},
			{id: "aux-45m", owner: "cc1\x00auxiliary\x00summary-extraction", ccSession: "cc1", auxiliary: true, branch: "k1", model: "m1", idleSince: now.Add(-45 * time.Minute)},
			// Already expired main (> 2h) must be pruned, never resurrected by touchMain.
			{id: "main-expired", owner: "cc2\x00main", ccSession: "cc2", main: true, model: "m1", idleSince: now.Add(-acpMainIdleTimeout - time.Minute)},
		},
	}
	c.touchMain("cc1")
	c.touchMain("cc2")
	c.touchMain("") // empty ccSession must be a no-op

	got := map[acp.SessionId]*acpSession{}
	for _, s := range c.idle {
		got[s.id] = s
	}
	if got["sub-35m"] != nil {
		t.Fatal("subagent idle 35m must expire at acpIdleTimeout even when branch is set")
	}
	if got["main-expired"] != nil {
		t.Fatal("already-expired main session must not be resurrected by touchMain")
	}
	if got["aux-45m"] == nil {
		t.Fatal("auxiliary session idle 45m should survive under acpMainIdleTimeout")
	}
	if got["main-45m"] == nil || time.Since(got["main-45m"].idleSince) > 5*time.Second {
		t.Fatalf("main-45m should have been refreshed by touchMain, got %+v", got["main-45m"])
	}
}

func TestACPStaleSessionDetectionAndTransparentRetry(t *testing.T) {
	// Unit check on stale RPC error classification.
	if !isStaleSessionRPCError(&acp.RequestError{Code: -32602, Message: "session not found"}, "m1") {
		t.Fatal("expected session not found to classify as stale")
	}
	if isStaleSessionRPCError(&acp.RequestError{Code: acpAuthRequired, Message: "session expired"}, "m1") {
		t.Fatal("auth required must not classify as stale")
	}
	if isStaleSessionRPCError(&acp.RequestError{Code: -32603, Message: "RESOURCE_EXHAUSTED: session rate limit"}, "m1") {
		t.Fatal("rate limit refusal must not classify as stale")
	}
	if isStaleSessionRPCError(&acp.RequestError{Code: -32603, Message: "Internal error"}, "m1") {
		t.Fatal("generic internal error must not classify as stale")
	}

	// End-to-end: Turn 2 reuses Turn 1's session, fakeACP returns "session not found", and NeoSwitch transparently retries in a fresh session.
	a := newFakeACP(t, "stale-on-reuse")
	r1 := from(toolsRequest("hello", "Read"), "main", "main")
	h1, a1 := historyOf(t, a, r1)
	r2 := from(continueWith(r1, a1, "second turn"), "main", "main")
	h2, _ := historyOf(t, a, r2)
	if h2.session == h1.session || h2.prompts != 1 {
		t.Fatalf("expected transparent fresh session after stale rejection, got %+v after %+v", h2, h1)
	}
}

func TestACPSessionForkAuxiliaryCrossModelAndFallback(t *testing.T) {
	parseForkText := func(t *testing.T, resp *genai.GenerateContentResponse) (sid string, prompts, promptLen int, attrs map[string]string) {
		t.Helper()
		fields := strings.Fields(generatedText(t, resp))
		if len(fields) < 7 {
			t.Fatalf("unexpected fork-history answer: %q", generatedText(t, resp))
		}
		sid = fields[0]
		_, _ = fmt.Sscanf(fields[1], "%d", &prompts)
		_, _ = fmt.Sscanf(fields[2], "%d", &promptLen)
		attrs = map[string]string{}
		for _, f := range fields[3:] {
			if k, v, ok := strings.Cut(f, "="); ok {
				attrs[k] = v
			}
		}
		return sid, prompts, promptLen, attrs
	}

	t.Run("forks idle main session for same-model and cross-model auxiliary requests without polluting main", func(t *testing.T) {
		a := newFakeACP(t, "fork-history")
		a.background = "gemini-a-flash"
		a.backgroundExplicit = true
		bigBody := strings.Repeat("history-payload ", 300)
		r1 := from(toolsRequest(bigBody, "Read"), "main", "main")
		resp1, err := a.Generate(context.Background(), r1)
		if err != nil {
			t.Fatal(err)
		}
		s1, p1, len1, attrs1 := parseForkText(t, resp1)
		if p1 != 1 || attrs1["parent"] != "none" || attrs1["sys"] != "true" {
			t.Fatalf("main turn 1: sid=%s p=%d attrs=%v", s1, p1, attrs1)
		}

		// Same-model auxiliary summary-extraction with tools: forks s1 without replaying bigBody.
		rAux := from(continueWith(r1, generatedText(t, resp1), "extract memory"), "auxiliary", "summary-extraction")
		respAux, err := a.Generate(context.Background(), rAux)
		if err != nil {
			t.Fatal(err)
		}
		sAux, pAux, lenAux, attrsAux := parseForkText(t, respAux)
		if sAux == s1 || pAux != 1 || attrsAux["parent"] != s1 || attrsAux["model"] != a.model || attrsAux["sys"] != "true" || attrsAux["tools_removed"] != "false" {
			t.Fatalf("aux summary fork: sid=%s p=%d attrs=%v, want fork of %s on %s", sAux, pAux, attrsAux, s1, a.model)
		}
		if lenAux >= len1/2 {
			t.Fatalf("aux summary fork sent %d bytes (turn 1 was %d), expected incremental prompt without replay", lenAux, len1)
		}

		// Cross-model background followup-generation (no tools): forks s1, switches to background model, notes tools removed.
		rFollow := from(continueWith(r1, generatedText(t, resp1), "suggest next prompt"), "auxiliary", "followup-generation")
		rFollow.Config = nil
		respFollow, err := a.Generate(context.Background(), rFollow)
		if err != nil {
			t.Fatal(err)
		}
		sFollow, pFollow, lenFollow, attrsFollow := parseForkText(t, respFollow)
		if sFollow == s1 || pFollow != 1 || attrsFollow["parent"] != s1 || attrsFollow["model"] != "gemini-a-flash" || attrsFollow["sys"] != "true" || attrsFollow["tools_removed"] != "true" {
			t.Fatalf("followup fork: sid=%s p=%d attrs=%v, want fork of %s on gemini-a-flash with tools_removed=true", sFollow, pFollow, attrsFollow, s1)
		}
		if lenFollow >= len1/2 {
			t.Fatalf("followup fork sent %d bytes (turn 1 was %d), expected incremental prompt", lenFollow, len1)
		}

		// Main turn 2 still reuses original s1 cleanly.
		r2 := from(continueWith(r1, generatedText(t, resp1), "main turn 2"), "main", "main")
		resp2, err := a.Generate(context.Background(), r2)
		if err != nil {
			t.Fatal(err)
		}
		s2, p2, _, attrs2 := parseForkText(t, resp2)
		if s2 != s1 || p2 != 2 || attrs2["parent"] != "none" {
			t.Fatalf("main turn 2: sid=%s p=%d attrs=%v, want original %s at prompt 2", s2, p2, attrs2, s1)
		}

		// Second summary-extraction reuses its own forked session sAux via s.branch instead of creating a new fork.
		rAux2 := from(continueWith(r2, generatedText(t, resp2), "extract memory 2"), "auxiliary", "summary-extraction")
		respAux2, err := a.Generate(context.Background(), rAux2)
		if err != nil {
			t.Fatal(err)
		}
		sAux2, pAux2, _, _ := parseForkText(t, respAux2)
		if sAux2 != sAux || pAux2 != 2 {
			t.Fatalf("aux summary turn 2: sid=%s p=%d, want reused %s at prompt 2", sAux2, pAux2, sAux)
		}

		// When main advances by more than one prompt budget, a stale branch forks main instead of replaying multiple prompts.
		chunk := strings.Repeat("m", acpPromptBudget/2+20_000)
		r3 := from(continueWith(r2, generatedText(t, resp2), chunk), "main", "main")
		resp3, err := a.Generate(context.Background(), r3)
		if err != nil {
			t.Fatal(err)
		}
		r4 := from(continueWith(r3, generatedText(t, resp3), chunk), "main", "main")
		resp4, err := a.Generate(context.Background(), r4)
		if err != nil {
			t.Fatal(err)
		}
		s4, _, _, _ := parseForkText(t, resp4)
		if s4 != s1 {
			t.Fatalf("main turn 4: sid=%s, want %s", s4, s1)
		}
		rAux3 := from(continueWith(r4, generatedText(t, resp4), "extract memory 3"), "auxiliary", "summary-extraction")
		respAux3, err := a.Generate(context.Background(), rAux3)
		if err != nil {
			t.Fatal(err)
		}
		sAux3, pAux3, lenAux3, attrsAux3 := parseForkText(t, respAux3)
		if sAux3 == sAux || sAux3 == s1 || pAux3 != 1 || attrsAux3["parent"] != s1 || attrsAux3["model"] != a.model {
			t.Fatalf("stale branch fork: sid=%s p=%d attrs=%v, want fresh fork of %s at prompt 1", sAux3, pAux3, attrsAux3, s1)
		}
		if lenAux3 >= acpPromptBudget/4 {
			t.Fatalf("stale branch fork sent %d bytes, expected small incremental prompt", lenAux3)
		}

		// If forking main would not reduce prompt count (e.g. main lacks a large auxiliary system prompt that sAux3 already holds), keep the existing branch session.
		auxSys := strings.Repeat("s", acpPromptBudget+20_000)
		rAuxSys := from(continueWith(r4, generatedText(t, resp4), "load aux system"), "auxiliary", "summary-extraction")
		rAuxSys.Config = &genai.GenerateContentConfig{
			SystemInstruction: genai.NewContentFromText(auxSys, genai.RoleUser),
			Tools:             r4.Config.Tools,
		}
		respAuxSys, err := a.Generate(context.Background(), rAuxSys)
		if err != nil {
			t.Fatal(err)
		}
		sAuxSys, _, _, _ := parseForkText(t, respAuxSys)
		r5 := from(continueWith(r4, generatedText(t, resp4), chunk), "main", "main")
		resp5, err := a.Generate(context.Background(), r5)
		if err != nil {
			t.Fatal(err)
		}
		r6 := from(continueWith(r5, generatedText(t, resp5), chunk), "main", "main")
		resp6, err := a.Generate(context.Background(), r6)
		if err != nil {
			t.Fatal(err)
		}
		rAux4 := from(continueWith(r6, generatedText(t, resp6), "extract memory 4"), "auxiliary", "summary-extraction")
		rAux4.Config = rAuxSys.Config
		respAux4, err := a.Generate(context.Background(), rAux4)
		if err != nil {
			t.Fatal(err)
		}
		sAux4, pAux4, _, _ := parseForkText(t, respAux4)
		if sAux4 != sAuxSys || pAux4 <= 1 {
			t.Fatalf("no-gain stale fork check: sid=%s p=%d, want reused %s with >1 prompts", sAux4, pAux4, sAuxSys)
		}
	})

	t.Run("falls back cleanly to fresh session when session/fork fails", func(t *testing.T) {
		a := newFakeACP(t, "fork-fail")
		r1 := from(toolsRequest("hello world", "Read"), "main", "main")
		resp1, err := a.Generate(context.Background(), r1)
		if err != nil {
			t.Fatal(err)
		}
		s1, _, _, _ := parseForkText(t, resp1)

		rAux := from(continueWith(r1, generatedText(t, resp1), "extract memory"), "auxiliary", "summary-extraction")
		respAux, err := a.Generate(context.Background(), rAux)
		if err != nil {
			t.Fatal(err)
		}
		sAux, pAux, _, attrsAux := parseForkText(t, respAux)
		if sAux == s1 || pAux != 1 || attrsAux["parent"] != "none" {
			t.Fatalf("fork fallback: sid=%s p=%d attrs=%v, want fresh non-forked session", sAux, pAux, attrsAux)
		}

		// When main later advances > 1 prompt and fork fails again, the stale branch session is continued cleanly.
		chunk := strings.Repeat("m", acpPromptBudget/2+20_000)
		r2 := from(continueWith(r1, generatedText(t, resp1), chunk), "main", "main")
		resp2, err := a.Generate(context.Background(), r2)
		if err != nil {
			t.Fatal(err)
		}
		r3 := from(continueWith(r2, generatedText(t, resp2), chunk), "main", "main")
		resp3, err := a.Generate(context.Background(), r3)
		if err != nil {
			t.Fatal(err)
		}
		rAux2 := from(continueWith(r3, generatedText(t, resp3), "extract memory 2"), "auxiliary", "summary-extraction")
		respAux2, err := a.Generate(context.Background(), rAux2)
		if err != nil {
			t.Fatal(err)
		}
		sAux2, pAux2, _, _ := parseForkText(t, respAux2)
		if sAux2 != sAux || pAux2 <= 1 {
			t.Fatalf("stale branch fork-fail fallback: sid=%s p=%d, want continued %s", sAux2, pAux2, sAux)
		}
	})

	t.Run("claim waits while idle source session is being forked", func(t *testing.T) {
		c := &acpConn{sessionFork: true}
		c.cond = sync.NewCond(&c.mu)
		contents := []*genai.Content{
			{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "u1"}}},
			{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "a1"}}},
			{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "u2"}}},
		}
		keys := historyKeys(contents)
		s := &acpSession{id: "main-1", owner: "cc1\x00main", ccSession: "cc1", main: true, model: "m1", key: keys[2], idleSince: time.Now()}
		c.idle = []*acpSession{s}

		// minFrom == 2 must skip and not pin s (which is at keys[2]).
		if src, fromIdx, rel := c.acquireForkSource(keys, "cc1", "m1", 2); src != nil || fromIdx != 0 || rel != nil || s.forking != 0 {
			t.Fatalf("acquireForkSource(minFrom=2): src=%v from=%d relNonNil=%t forking=%d", src, fromIdx, rel != nil, s.forking)
		}

		src, fromIdx, release := c.acquireForkSource(keys, "cc1", "m1", 1)
		if src != s || fromIdx != 2 {
			t.Fatalf("acquireForkSource: src=%v from=%d", src, fromIdx)
		}
		claimed := make(chan *acpSession, 1)
		go func() {
			got, _, _ := c.claim(keys, roleMain, "cc1\x00main", "m1")
			claimed <- got
		}()
		select {
		case got := <-claimed:
			t.Fatalf("claim returned %v while fork was still in progress", got)
		case <-time.After(30 * time.Millisecond):
		}
		release()
		select {
		case got := <-claimed:
			if got != s {
				t.Fatalf("claim returned %v, want %v", got, s)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("claim did not unblock after fork release")
		}
	})
}
