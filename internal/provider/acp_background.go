package provider

import (
	"os"
	"strings"

	"github.com/yldm-ai/neo-switch/internal/translate"
)

// Background model.
//
// At the end of every turn Claude Code asks for a prompt suggestion, and it names sessions with short side requests. Answering them with the main model spends that model's quota on work nobody reads closely; agy reports quotas per model ("You have exhausted your quota on this model"). So these requests go to a cheaper model of the same plan, and everything that builds on the conversation keeps the main model: the main thread, compactions, subagents, workflow agents, memory extraction, and Claude Code's WebSearch.
//
// Claude Code's hint headers (translate.Origin) tell the requests apart:
//   - A prompt suggestion is class auxiliary, kind followup-generation.
//   - A session title and Claude Code's other tool-free side queries are kind summary-extraction without tools.
//   - Memory extraction and the away summary are summary-extraction too, but forked with the main thread's tools. The two cannot be told apart, so both keep the main model.

// DefaultBackgroundModel is the preferred model for background requests and Auto Mode safeguards unless NEOSWITCH_BACKGROUND_MODEL names another model.
const DefaultBackgroundModel = "gemini-4-hydrogen"

// defaultBackgroundModels is the preference order resolved against agy's advertised model catalog when NEOSWITCH_BACKGROUND_MODEL is unset.
// Gemini 4 Hydrogen is the fast tier on current agy (1.5.21+); Carbon is the mid-tier fallback; Gemini 3.8 Flash preserves older agy/plans.
var defaultBackgroundModels = []string{DefaultBackgroundModel, "gemini-4-carbon", "gemini-3.8-flash"}

// backgroundModel returns the configured background model, or "" when background requests stay on the main model:
//   - NEOSWITCH_BACKGROUND_MODEL=main keeps them on the main model.
//   - A NEOSWITCH_BACKGROUND_MODEL naming a model selects that model explicitly.
//   - Without the variable, DefaultBackgroundModel selects the default fallback ladder, unless GEMINI_MODEL chose a main model other than the default: that choice is the user's, and might already be the cheaper one.
func backgroundModel(main string) string {
	model, _ := backgroundModelConfig(main)
	return model
}

func backgroundModelConfig(main string) (string, bool) {
	background, set := os.LookupEnv("NEOSWITCH_BACKGROUND_MODEL")
	background = strings.TrimSpace(background)
	switch {
	case strings.EqualFold(background, "main"):
		return "", false
	case set && background != "":
		if background == main {
			return "", false
		}
		return background, true
	case main != DefaultModel:
		return "", false
	default:
		if DefaultBackgroundModel == main {
			return "", false
		}
		return DefaultBackgroundModel, false
	}
}

// backgroundCandidates returns the ordered models to look for in agy's advertised catalog.
// An explicit override tries only that model; the default setting walks defaultBackgroundModels.
func (a *AntigravityACP) backgroundCandidates() []string {
	if a.background == "" {
		return nil
	}
	if !a.backgroundExplicit && a.background == DefaultBackgroundModel {
		return defaultBackgroundModels
	}
	return []string{a.background}
}

// modelFor returns the model that answers the request on c.
func (a *AntigravityACP) modelFor(c *acpConn, req translate.Request) string {
	if a.background == "" || !backgroundRequest(req) {
		return a.model
	}
	if resolved, model, missing := c.resolvedBackground(); resolved {
		if missing || model == "" {
			return a.model
		}
		return model
	}
	return a.background
}

// lowThinkingRequest reports whether a request should be capped at low thinking: client-side Auto Mode safety checks, every background-model request (prompt suggestions, titles), plus auxiliary summary-extraction (session-level memory extraction / away summaries and agent-scoped subagent progress summaries), which stay on the main model when carrying tools or an agent ID but do not need high/xhigh reasoning depth that can push background jobs past Claude Code's cancellation timeout.
func lowThinkingRequest(req translate.Request) bool {
	if req.WebSearch != nil {
		return false
	}
	o := req.Origin
	if o.AutoModeCheck {
		return true
	}
	if o.Class != "auxiliary" {
		return false
	}
	return o.Kind == "followup-generation" || o.Kind == "summary-extraction"
}

// backgroundRequest reports whether a request is one of Claude Code's background requests the background model answers.
func backgroundRequest(req translate.Request) bool {
	if !lowThinkingRequest(req) {
		return false
	}
	if req.Origin.AutoModeCheck {
		return true
	}
	if req.Origin.Agent != "" {
		return false
	}
	return req.Origin.Kind != "summary-extraction" || req.Config == nil || len(req.Config.Tools) == 0
}
