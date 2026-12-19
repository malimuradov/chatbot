package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"chatbot/bridge/internal/dbapi"
	"chatbot/bridge/rules"
)

// stringList is a repeatable string flag.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return errors.New("empty value")
	}
	*s = append(*s, v)
	return nil
}

// runRulesCommand implements "bridge rules check <file> [flags]" and returns
// the process exit code: 0 pass, 1 violations (including review), 2 error.
func runRulesCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "check" {
		fmt.Fprintln(stderr, "usage: bridge rules check [-rules FILE] [-dialog ID] [-channel NAME] [-label LABEL] <draft-file>")
		return 2
	}
	fs := flag.NewFlagSet("rules check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rulesPath := fs.String("rules", "", "bot rules file (default BOT_RULES_PATH or rules/bot_rules.json)")
	dialog := fs.String("dialog", "", "chat dialogId for per-chat rules")
	channel := fs.String("channel", "bitrix", "chat channel for per-chat rules")
	var labels stringList
	fs.Var(&labels, "label", "chat label for per-chat rules (repeatable)")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: bridge rules check [-rules FILE] [-dialog ID] [-channel NAME] [-label LABEL] <draft-file>")
		return 2
	}
	if err := loadDotEnv(".env"); err != nil {
		fmt.Fprintf(stderr, "rules check: read .env: %v\n", err)
		return 2
	}
	path := strings.TrimSpace(*rulesPath)
	if path == "" {
		path = strings.TrimSpace(os.Getenv("BOT_RULES_PATH"))
	}
	if path == "" {
		path = defaultBotRulesPath
	}
	set, err := rules.LoadBot(path)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 2
	}
	draftPath := fs.Arg(0)
	info, err := os.Stat(draftPath)
	if err != nil {
		fmt.Fprintf(stderr, "rules check: %v\n", err)
		return 2
	}
	if info.Size() > 2<<20 {
		fmt.Fprintf(stderr, "rules check: draft file is too large (%d bytes)\n", info.Size())
		return 2
	}
	data, err := os.ReadFile(draftPath)
	if err != nil {
		fmt.Fprintf(stderr, "rules check: %v\n", err)
		return 2
	}
	violations, err := set.Check(rules.BotContext{
		DialogID: strings.TrimSpace(*dialog),
		Channel:  strings.TrimSpace(*channel),
		Labels:   labels,
	}, string(data))
	if err != nil {
		fmt.Fprintf(stderr, "rules check: %v\n", err)
		return 2
	}
	if len(violations) == 0 {
		fmt.Fprintln(stdout, "OK: нарушений нет")
		return 0
	}
	for _, v := range violations {
		fmt.Fprintf(stdout, "[%s] %s (%s): %s — %s\n", v.Severity, v.RuleID, v.Type, v.Explanation, v.Detail)
	}
	fmt.Fprintf(stdout, "Нарушений: %d\n", len(violations))
	return 1
}

// runDBCommand implements the explicit admin write command:
//
//	bridge db write -method POST -path /... -body-file payload.json
//
// It is the only caller allowed to construct a Writer, and only when
// DB_MODE=read_write. The bot process itself never creates a Writer.
func runDBCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "write" {
		fmt.Fprintln(stderr, "usage: bridge db write -method POST -path /... -body-file FILE [-content-type TYPE]")
		return 2
	}
	fs := flag.NewFlagSet("db write", flag.ContinueOnError)
	fs.SetOutput(stderr)
	method := fs.String("method", "POST", "write method: POST, PUT, PATCH or DELETE")
	path := fs.String("path", "", "relative DB API path starting with /")
	bodyFile := fs.String("body-file", "", "file with the exact request body bytes")
	contentType := fs.String("content-type", "application/json", "request Content-Type")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() != 0 || strings.TrimSpace(*path) == "" || strings.TrimSpace(*bodyFile) == "" {
		fmt.Fprintln(stderr, "usage: bridge db write -method POST -path /... -body-file FILE [-content-type TYPE]")
		return 2
	}
	if err := loadDotEnv(".env"); err != nil {
		fmt.Fprintf(stderr, "db write: read .env: %v\n", err)
		return 2
	}
	cfg, err := dbapi.LoadConfigFrom(os.Getenv)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 2
	}
	body, err := os.ReadFile(*bodyFile)
	if err != nil {
		fmt.Fprintf(stderr, "db write: %v\n", err)
		return 2
	}
	approver := strings.TrimSpace(os.Getenv("USERNAME"))
	if approver == "" {
		approver = strings.TrimSpace(os.Getenv("USER"))
	}
	gate := dbapi.NewStdinApprovalGate(os.Stdin, stdout, approver)
	writer, err := dbapi.NewWriter(cfg, gate)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	resp, err := writer.Write(context.Background(), dbapi.WriteRequest{
		Method:      *method,
		Path:        *path,
		Body:        body,
		ContentType: *contentType,
	})
	if err != nil {
		fmt.Fprintf(stderr, "db write: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Выполнено: HTTP %d\n", resp.StatusCode)
	if len(resp.Body) > 0 {
		_, _ = stdout.Write(resp.Body)
		if resp.Body[len(resp.Body)-1] != '\n' {
			fmt.Fprintln(stdout)
		}
	}
	return 0
}
