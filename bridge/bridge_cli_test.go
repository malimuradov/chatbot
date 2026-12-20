package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTempFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRulesCheckCLI(t *testing.T) {
	rulesPath := writeTempFile(t, "bot_rules.json", `{
	  "version": 1,
	  "globalRules": [
	    {"id":"r-hard","enabled":true,"severity":"hard","type":"forbidden_phrases",
	     "phrases":["запрещено"],"explanation":"Нельзя использовать запрещённую фразу"}
	  ],
	  "chatRules": [
	    {"id":"vip-chat","match":{"labels":["vip"]},"rules":[
	      {"id":"r-vip","enabled":true,"severity":"review","type":"max_length",
	       "maxLength":5,"explanation":"VIP-лимит"}
	    ]}
	  ]
	}`)
	badDraft := writeTempFile(t, "bad.txt", "Это запрещено")
	okDraft := writeTempFile(t, "ok.txt", "Обычный ответ")

	var out, errOut bytes.Buffer
	code := runRulesCommand([]string{"check", "-rules", rulesPath, badDraft}, &out, &errOut)
	if code != 1 {
		t.Fatalf("bad draft exit = %d, want 1; out=%q err=%q", code, out.String(), errOut.String())
	}
	for _, want := range []string{"r-hard", "hard", "Нельзя использовать запрещённую фразу"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("CLI output missing %q: %q", want, out.String())
		}
	}

	out.Reset()
	code = runRulesCommand([]string{"check", "-rules", rulesPath, okDraft}, &out, &errOut)
	if code != 0 || !strings.Contains(out.String(), "OK") {
		t.Fatalf("ok draft: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	// Label-matched chat rule fires only when the label is supplied.
	out.Reset()
	code = runRulesCommand([]string{"check", "-rules", rulesPath, "-label", "vip", okDraft}, &out, &errOut)
	if code != 1 || !strings.Contains(out.String(), "r-vip") || !strings.Contains(out.String(), "review") {
		t.Fatalf("vip label: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	// Rule load failure returns exit code 2 and never passes.
	out.Reset()
	code = runRulesCommand([]string{"check", "-rules", filepath.Join(t.TempDir(), "missing.json"), okDraft}, &out, &errOut)
	if code != 2 {
		t.Fatalf("missing rules exit = %d, want 2", code)
	}
	invalid := writeTempFile(t, "invalid.json", `{"version":1,"globalRules":[{"id":"x"}]}`)
	code = runRulesCommand([]string{"check", "-rules", invalid, okDraft}, &out, &errOut)
	if code != 2 {
		t.Fatalf("invalid rules exit = %d, want 2", code)
	}

	// Missing draft file is an error.
	code = runRulesCommand([]string{"check", "-rules", rulesPath, filepath.Join(t.TempDir(), "nope.txt")}, &out, &errOut)
	if code != 2 {
		t.Fatalf("missing draft exit = %d, want 2", code)
	}

	// Usage errors.
	if code := runRulesCommand([]string{"nope"}, &out, &errOut); code != 2 {
		t.Fatalf("bad subcommand exit = %d", code)
	}
}

func TestRulesCheckCLIWithBundledRules(t *testing.T) {
	draft := writeTempFile(t, "draft.txt", "Здравствуйте! Уточните, пожалуйста, нужную деталь и автомобиль.")
	var out, errOut bytes.Buffer
	code := runRulesCommand([]string{"check", "-rules", "rules/bot_rules.json", draft}, &out, &errOut)
	if code != 0 || !strings.Contains(out.String(), "OK") {
		t.Fatalf("bundled rules: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	bad := writeTempFile(t, "bad.txt", "Эта деталь 100% подходит.")
	out.Reset()
	code = runRulesCommand([]string{"check", "-rules", "rules/bot_rules.json", bad}, &out, &errOut)
	if code != 1 || !strings.Contains(out.String(), "no-fitment-guarantees") {
		t.Fatalf("bundled rules accepted guarantee phrase: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}
