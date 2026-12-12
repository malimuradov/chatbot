package engine

import (
	"context"
	"strings"

	"chatbot.local/bot/internal/answer"
	"chatbot.local/bot/internal/bundle"
	"chatbot.local/bot/internal/flow"
	"chatbot.local/bot/internal/llm"
	"chatbot.local/bot/internal/session"
)

type flowRun struct {
	Text         string
	Sources      []answer.Source
	Citations    []int
	Options      []Option
	Handoff      bool
	Ended        bool
	Degraded     bool
	Active       bool
	NodeID       string
	Model        string
	Usage        llm.Usage
	LLMLatencyMS float64
	TTFTMS       float64
}

func (r flowRun) response(lang, flowID string) Response {
	if !r.Active {
		flowID = ""
	}
	return Response{
		Text:         r.Text,
		Lang:         lang,
		Sources:      r.Sources,
		Citations:    r.Citations,
		Options:      r.Options,
		Handoff:      r.Handoff,
		Ended:        r.Ended,
		Degraded:     r.Degraded,
		FlowID:       flowID,
		NodeID:       r.NodeID,
		Model:        r.Model,
		Usage:        r.Usage,
		LLMLatencyMS: r.LLMLatencyMS,
		TTFTMS:       r.TTFTMS,
	}
}

func (r flowRun) withPrefix(prefix string) flowRun {
	if strings.TrimSpace(prefix) == "" {
		return r
	}
	if strings.TrimSpace(r.Text) == "" {
		r.Text = prefix
	} else {
		r.Text = prefix + "\n\n" + r.Text
	}
	return r
}

func (r *flowRun) appendText(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if strings.TrimSpace(r.Text) == "" {
		r.Text = text
		return
	}
	r.Text += "\n\n" + text
}

func (r *flowRun) mergeSources(sources []answer.Source) {
	r.Sources = append(r.Sources, sources...)
}

// executeFlow walks from nodeID until it reaches a question, handoff, end, or
// the step cap. It mutates state so the next turn resumes at the question.
func (e *Engine) executeFlow(ctx context.Context, state *session.State, machine *flow.Machine, nodeID, question, lang string, history []answer.Turn, stream bool, onDelta func(delta, full string) error) (flowRun, error) {
	_ = stream // flow node text is never streamed; kb_lookup answers are buffered
	_ = onDelta
	run := flowRun{}
	current := nodeID
	for step := 0; step < maxFlowSteps; step++ {
		node, ok := machine.Node(current)
		if !ok {
			e.clearFlow(state)
			run.appendText(e.ui(lang, "error"))
			return run, nil
		}
		switch node.Type {
		case "info":
			run.appendText(localized(node.Text, lang, e.defaultLang()))
			if node.Next == "" {
				e.clearFlow(state)
				run.Ended = true
				return run, nil
			}
			current = node.Next
		case "answer":
			run.appendText(localized(node.Text, lang, e.defaultLang()))
			if srcs := e.flowSources(node, lang); len(srcs) > 0 {
				run.mergeSources(srcs)
				if block := answer.FormatSources(e.ui(lang, "sources_header"), srcs); block != "" {
					run.appendText(block)
				}
			}
			if node.Next == "" {
				e.clearFlow(state)
				run.Ended = true
				return run, nil
			}
			current = node.Next
		case "kb_lookup":
			run.appendText(localized(node.Text, lang, e.defaultLang()))
			query := localized(node.Query, lang, e.defaultLang())
			if strings.TrimSpace(query) == "" {
				query = question
			}
			kb, err := e.answerKB(ctx, query, lang, history, nil, false, false, nil)
			if err != nil {
				return run, err
			}
			run.appendText(kb.Text)
			run.mergeSources(kb.Sources)
			run.Citations = append(run.Citations, kb.Citations...)
			if kb.Model != "" {
				run.Model = kb.Model
			}
			run.Usage.PromptTokens += kb.Usage.PromptTokens
			run.Usage.CompletionTokens += kb.Usage.CompletionTokens
			run.LLMLatencyMS += kb.LLMLatencyMS
			if kb.TTFTMS > 0 && (run.TTFTMS == 0 || kb.TTFTMS < run.TTFTMS) {
				run.TTFTMS = kb.TTFTMS
			}
			if kb.Degraded {
				run.Degraded = true
			}
			if kb.Handoff {
				run.Handoff = true
			}
			if node.Next == "" {
				e.clearFlow(state)
				run.Ended = true
				return run, nil
			}
			current = node.Next
		case "question":
			run.appendText(localized(node.Text, lang, e.defaultLang()))
			state.NodeID = node.ID
			run.NodeID = node.ID
			run.Active = true
			run.Options = questionOptions(node, lang, e.defaultLang())
			return run, nil
		case "handoff":
			text := localized(node.Text, lang, e.defaultLang())
			if strings.TrimSpace(text) == "" {
				text = e.ui(lang, "handoff")
			}
			run.appendText(text)
			run.Handoff = true
			e.clearFlow(state)
			return run, nil
		case "end":
			run.appendText(localized(node.Text, lang, e.defaultLang()))
			run.Ended = true
			e.clearFlow(state)
			return run, nil
		default:
			e.clearFlow(state)
			run.appendText(e.ui(lang, "error"))
			return run, nil
		}
	}
	e.clearFlow(state)
	run.appendText(e.ui(lang, "error"))
	run.Ended = true
	return run, nil
}

func (e *Engine) clearFlow(state *session.State) {
	state.FlowID, state.NodeID, state.Stack = "", "", nil
}

func (e *Engine) flowSources(node *bundle.FlowNode, lang string) []answer.Source {
	if len(node.Sources) == 0 {
		return nil
	}
	out := make([]answer.Source, 0, len(node.Sources))
	for i, id := range node.Sources {
		out = append(out, answer.Source{
			Index:    i + 1,
			DocID:    id,
			DocTitle: e.b.DocTitle(id),
		})
	}
	_ = lang
	return out
}
