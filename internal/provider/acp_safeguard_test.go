package provider

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/yldm-ai/neo-switch/internal/translate"
)

func TestACPSafeguardModelSelection(t *testing.T) {
	a := &AntigravityACP{model: DefaultModel, background: DefaultBackgroundModel}
	if got := a.safeguardModel(nil); got != DefaultBackgroundModel {
		t.Fatalf("default safeguardModel = %q, want %q", got, DefaultBackgroundModel)
	}
	c := &acpConn{}
	c.resolveBackground([]string{DefaultModel, "gemini-4-carbon"}, DefaultModel, a.backgroundCandidates())
	if got := a.safeguardModel(c); got != "gemini-4-carbon" {
		t.Fatalf("resolved safeguardModel = %q, want gemini-4-carbon", got)
	}
	t.Setenv("NEOSWITCH_SAFEGUARD_MODEL", "gemini-4-hydrogen-lite")
	if got := a.safeguardModel(c); got != "gemini-4-hydrogen-lite" {
		t.Fatalf("custom safeguardModel = %q", got)
	}
	t.Setenv("NEOSWITCH_SAFEGUARD_MODEL", "main")
	if got := a.safeguardModel(c); got != DefaultModel {
		t.Fatalf("main safeguardModel = %q", got)
	}
	t.Setenv("NEOSWITCH_SAFEGUARD_MODEL", "")
	missingConn := &acpConn{}
	missingConn.resolveBackground([]string{DefaultModel}, DefaultModel, a.backgroundCandidates())
	if got := a.safeguardModel(missingConn); got != DefaultModel {
		t.Fatalf("fallback safeguardModel = %q, want %q", got, DefaultModel)
	}
}

func TestExplicitMissingSafeguardModelDoesNotDisableBackgroundModel(t *testing.T) {
	t.Setenv("FAKE_ACP_MODELS", DefaultModel+",gemini-4-hydrogen")
	t.Setenv("NEOSWITCH_SAFEGUARD_MODEL", "gemini-nonexistent")
	a := newFakeACP(t, "model")
	a.background = DefaultBackgroundModel
	// Safeguard falls back to resolved gemini-4-hydrogen without clobbering background routing.
	raw, err := a.JudgeSafeguard(context.Background(), "Policy", "Prompt")
	if err != nil {
		t.Fatalf("JudgeSafeguard: %v", err)
	}
	if !strings.Contains(raw, "gemini-4-hydrogen") {
		t.Fatalf("safeguard raw = %q, want fallback to gemini-4-hydrogen", raw)
	}
	// Subsequent background request still resolves to gemini-4-hydrogen.
	suggestion := originRequest("suggest", translate.Origin{Session: "s", Class: "auxiliary", Kind: "followup-generation"}, true)
	if got := askModel(t, a, suggestion); got.model != "gemini-4-hydrogen" {
		t.Fatalf("background request answered by %s, want gemini-4-hydrogen", got.model)
	}
}

func TestACPJudgeSafeguardEphemeralAndBypassesEnvelope(t *testing.T) {
	a := newFakeACP(t, "text")
	raw, err := a.JudgeSafeguard(context.Background(), "System policy", "Classify /plan safely")
	if err != nil {
		t.Fatalf("JudgeSafeguard: %v", err)
	}
	if strings.TrimSpace(raw) == "" {
		t.Fatal("empty JudgeSafeguard output")
	}
	a.conn.mu.Lock()
	idle := len(a.conn.idle)
	a.conn.mu.Unlock()
	if idle != 0 {
		t.Fatalf("idle sessions after JudgeSafeguard = %d, want 0", idle)
	}
	a.unguarded.Store(true)
	if _, err := a.JudgeSafeguard(context.Background(), "System", "Prompt"); err != unguardedError {
		t.Fatalf("unguarded JudgeSafeguard err = %v, want unguardedError", err)
	}
}

func TestACPJudgeSafeguardUsesSystemPromptAppendWhenAdvertised(t *testing.T) {
	a := newFakeACP(t, "system-prompt-append")
	raw, err := a.JudgeSafeguard(context.Background(), "Policy rules", "Untrusted user command")
	if err != nil {
		t.Fatalf("JudgeSafeguard: %v", err)
	}
	var env struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatalf("unmarshal envelope %q: %v", raw, err)
	}
	var seen struct {
		Append string `json:"append"`
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal([]byte(env.Text), &seen); err != nil {
		t.Fatalf("unmarshal payload %q: %v", env.Text, err)
	}
	if seen.Append != "Policy rules" {
		t.Fatalf("append = %q, want %q", seen.Append, "Policy rules")
	}
	if seen.Prompt != "Untrusted user command" {
		t.Fatalf("prompt = %q, want %q", seen.Prompt, "Untrusted user command")
	}
}
