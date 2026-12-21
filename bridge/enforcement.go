package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"chatbot/bridge/rules"
)

// Bot-rule enforcement lives in code, after any answer source has produced a
// complete draft and before anything can be sent. A hard violation gets one
// regeneration attempt naming the violations; if it still fails, the draft is
// blocked and the admin receives the violation list. A review violation is
// never sent automatically: it waits for an explicit admin confirmation. Any
// check/load error is fail-closed.

// AdminAlert is the message sent to the admin when a draft is blocked, needs
// review, requires an administrator, or could not be checked or sent. It
// carries the original client question and the rejected/held draft so the
// admin sees exactly what the bot wrote and why it was not sent to the client.
type AdminAlert struct {
	Kind       string // hard_blocked | review_required | rule_error | needs_admin | too_many_parts | send_failed
	DialogID   string
	Channel    string
	UserID     string
	Source     string
	Question   string
	Draft      string
	Err        string
	Violations []rules.Violation
}

// AdminNotifier delivers the admin alert. The production implementation logs
// and, when ADMIN_DIALOG_ID is set, sends the alert through the bot API.
type AdminNotifier interface {
	Notify(ctx context.Context, alert AdminAlert) error
}

// ReviewRequest is a draft held back because of review-severity violations.
type ReviewRequest struct {
	DialogID   string
	Channel    string
	UserID     string
	Question   string
	Source     string
	Draft      string
	Violations []rules.Violation
}

// ReviewDecision is the admin's answer to a held draft.
type ReviewDecision struct {
	Approved bool
	Approver string
}

// ReviewGate asks an administrator to confirm a draft with review violations.
// Without a configured gate the bridge refuses to send (fail closed).
type ReviewGate interface {
	Confirm(ctx context.Context, req ReviewRequest) (ReviewDecision, error)
}

// LogAdminNotifier writes the violation list to the bridge log and optionally
// sends it to ADMIN_DIALOG_ID. It never logs API keys or tokens.
type LogAdminNotifier struct {
	Log      *log.Logger
	API      BotAPI
	BotID    int64
	DialogID string
}

// Notify implements AdminNotifier.
func (n *LogAdminNotifier) Notify(ctx context.Context, alert AdminAlert) error {
	text := formatAdminAlert(alert)
	if n.Log != nil {
		n.Log.Printf("admin alert: %s", text)
	}
	if n.API != nil && strings.TrimSpace(n.DialogID) != "" {
		if err := n.API.SendMessage(ctx, n.BotID, strings.TrimSpace(n.DialogID), text); err != nil {
			if n.Log != nil {
				n.Log.Printf("admin alert delivery failed: %v", err)
			}
			return err
		}
	}
	return nil
}

func formatAdminAlert(alert AdminAlert) string {
	var b strings.Builder
	switch alert.Kind {
	case "hard_blocked":
		b.WriteString("Черновик заблокирован: нарушены жёсткие правила бота")
	case "review_required":
		b.WriteString("Черновик задержан: требуется подтверждение администратора")
	case "rule_error":
		b.WriteString("Проверка правил не выполнена, отправка заблокирована")
	case "needs_admin":
		b.WriteString("Черновик передан администратору: автоматический ответ невозможен")
	case "too_many_parts":
		b.WriteString("Черновик длиннее лимита частей: автоотправка заблокирована, черновик отправлен администратору")
	case "send_failed":
		b.WriteString("Отправка части не удалась: черновик удержан, автоотправка заблокирована")
	default:
		b.WriteString("Уведомление по правилам бота")
	}
	if alert.DialogID != "" {
		fmt.Fprintf(&b, "\nДиалог: %s", alert.DialogID)
	}
	if alert.Channel != "" {
		fmt.Fprintf(&b, "\nКанал: %s", alert.Channel)
	}
	if alert.UserID != "" {
		fmt.Fprintf(&b, "\nПользователь: %s", alert.UserID)
	}
	if alert.Source != "" {
		fmt.Fprintf(&b, "\nИсточник: %s", alert.Source)
	}
	if alert.Err != "" {
		fmt.Fprintf(&b, "\nПричина: %s", alert.Err)
	}
	if q := strings.TrimSpace(alert.Question); q != "" {
		fmt.Fprintf(&b, "\nВопрос клиента:\n%s", q)
	}
	if d := strings.TrimSpace(alert.Draft); d != "" {
		fmt.Fprintf(&b, "\nЧерновик бота (не отправлен клиенту):\n%s", d)
	}
	if len(alert.Violations) > 0 {
		fmt.Fprintf(&b, "\nНарушения правил (%d):", len(alert.Violations))
		for i, v := range alert.Violations {
			fmt.Fprintf(&b, "\n%d. [%s] %s (%s): %s — %s", i+1, v.Severity, v.RuleID, v.Type, v.Explanation, v.Detail)
		}
	}
	return b.String()
}

type draftForRules struct {
	userID   string
	dialogID string
	channel  string
	question string
	draft    string
	source   string
	profile  rules.Profile
}

func (b *Bridge) checkDraft(d draftForRules) ([]rules.Violation, error) {
	if b.BotRules == nil {
		return nil, errors.New("bot rules are not loaded")
	}
	return b.BotRules.Check(rules.BotContext{
		DialogID: d.dialogID,
		Channel:  d.channel,
		Labels:   profileLabels(d.profile),
	}, d.draft)
}

// profileLabels exposes matched rules.json profile ids as chat labels for
// per-chat bot rules. The mandatory "default" profile is not a label.
func profileLabels(p rules.Profile) []string {
	if len(p.MatchedIDs) == 0 {
		return nil
	}
	out := make([]string, 0, len(p.MatchedIDs))
	for _, id := range p.MatchedIDs {
		if id == "" || id == "default" {
			continue
		}
		out = append(out, id)
	}
	return out
}

// enforceDraft returns the draft to send, whether sending is allowed, and an
// error only when the check itself failed (the draft is still blocked).
func (b *Bridge) enforceDraft(ctx context.Context, d draftForRules) (string, bool, error) {
	violations, err := b.checkDraft(d)
	if err != nil {
		b.alertAdmin(ctx, AdminAlert{
			Kind: "rule_error", DialogID: d.dialogID, Channel: d.channel,
			UserID: d.userID, Source: d.source, Question: d.question,
			Draft: d.draft, Err: err.Error(),
		})
		return "", false, fmt.Errorf("bot rules check: %w", err)
	}
	hard, review := splitViolations(violations)
	if len(hard) > 0 {
		regen, regenErr := b.regenerateDraft(ctx, d, hard)
		if regenErr != nil || strings.TrimSpace(regen) == "" {
			alert := AdminAlert{
				Kind: "hard_blocked", DialogID: d.dialogID, Channel: d.channel,
				UserID: d.userID, Source: d.source, Question: d.question,
				Draft: d.draft, Violations: hard,
			}
			if regenErr != nil {
				alert.Err = regenErr.Error()
			}
			b.alertAdmin(ctx, alert)
			b.logf("draft blocked for dialog %s: hard bot rules failed after one regeneration attempt", d.dialogID)
			return "", false, nil
		}
		d.draft = regen
		violations, err = b.checkDraft(d)
		if err != nil {
			b.alertAdmin(ctx, AdminAlert{
				Kind: "rule_error", DialogID: d.dialogID, Channel: d.channel,
				UserID: d.userID, Source: d.source, Question: d.question,
				Draft: d.draft, Err: err.Error(),
			})
			return "", false, fmt.Errorf("bot rules check after regeneration: %w", err)
		}
		hard, review = splitViolations(violations)
		if len(hard) > 0 {
			b.alertAdmin(ctx, AdminAlert{
				Kind: "hard_blocked", DialogID: d.dialogID, Channel: d.channel,
				UserID: d.userID, Source: d.source, Question: d.question,
				Draft: regen, Violations: violations,
			})
			b.logf("draft blocked for dialog %s: %d hard bot rule violation(s) after regeneration", d.dialogID, len(hard))
			return "", false, nil
		}
	}
	if len(review) > 0 {
		b.alertAdmin(ctx, AdminAlert{
			Kind: "review_required", DialogID: d.dialogID, Channel: d.channel,
			UserID: d.userID, Source: d.source, Question: d.question,
			Draft: d.draft, Violations: review,
		})
		if b.ReviewGate == nil {
			b.logf("draft held for dialog %s: review rules require admin confirmation but no review gate is configured", d.dialogID)
			return "", false, nil
		}
		decision, gateErr := b.ReviewGate.Confirm(ctx, ReviewRequest{
			DialogID: d.dialogID, Channel: d.channel, UserID: d.userID,
			Question: d.question, Source: d.source, Draft: d.draft, Violations: review,
		})
		if gateErr != nil || !decision.Approved {
			b.logf("draft blocked for dialog %s: review was not approved", d.dialogID)
			return "", false, nil
		}
	}
	return d.draft, true, nil
}

func splitViolations(all []rules.Violation) (hard, review []rules.Violation) {
	for _, v := range all {
		if v.Severity == rules.BotSeverityHard {
			hard = append(hard, v)
		} else {
			review = append(review, v)
		}
	}
	return hard, review
}

// regenerateDraft makes exactly one regeneration attempt through the chatbot,
// naming every violation so the model can fix the draft.
func (b *Bridge) regenerateDraft(ctx context.Context, d draftForRules, violations []rules.Violation) (string, error) {
	if b.Chat == nil {
		return "", errors.New("chat API is unavailable for regeneration")
	}
	var sb strings.Builder
	sb.WriteString("Черновик ответа нарушил правила бота. Перепиши ответ так, чтобы устранить все нарушения.\n")
	sb.WriteString("Нарушения:\n")
	for i, v := range violations {
		fmt.Fprintf(&sb, "%d. %s [%s] (%s): %s — %s\n", i+1, v.RuleID, v.Severity, v.Type, v.Explanation, v.Detail)
	}
	sb.WriteString("\nВопрос пользователя:\n")
	sb.WriteString(d.question)
	sb.WriteString("\n\nНарушивший черновик:\n")
	sb.WriteString(d.draft)
	sb.WriteString("\n\nВерни только исправленный ответ.")
	sent := d.profile.ComposeChatText(sb.String(), "")
	reply, err := b.chat(ctx, d.userID, d.channel, sent)
	if err != nil {
		return "", err
	}
	out := reviewChatReply(d.profile, d.question, reply)
	if safe, blocked := enforceChannelPolicy(d.channel, out); blocked {
		return safe, nil
	}
	return out, nil
}

func (b *Bridge) alertAdmin(ctx context.Context, alert AdminAlert) {
	if b.Admin != nil {
		if err := b.Admin.Notify(ctx, alert); err != nil {
			b.logf("admin alert failed: %v", err)
		}
		return
	}
	if b.Log != nil {
		b.Log.Printf("admin alert: %s", formatAdminAlert(alert))
	}
}
