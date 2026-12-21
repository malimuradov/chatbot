package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

const adminChatUsage = `usage:
  bridge admin-chat create -title TITLE [-description TEXT] [-color COLOR] [-avatar URL]
                           [-users ID,ID,...] [-owner USER_ID] [-message TEXT]
  bridge admin-chat add-users -dialog chatN -users ID,ID,...
  bridge admin-chat users -dialog chatN [-limit 200]
  bridge admin-chat show -dialog chatN

The commands use the VibeCode Bot API with VIBE_API_KEY from the environment or
.env and the bot ID from VIBE_BOT_ID or VIBE_STATE_PATH (default bot-state.json).
They never print the API key. A group chat dialogId looks like chat123.`

type adminChatClient struct {
	client *VibeClient
	botID  int64
	base   string
}

// runAdminChatCommand implements the local bot-chat maintenance subcommands
// used to create the admin notification group and populate it with employees.
func runAdminChatCommand(args []string, stdout, stderr io.Writer) int {
	return runAdminChatCommandWith(args, stdout, stderr, func() (adminChatClient, error) {
		if err := loadDotEnv(".env"); err != nil {
			return adminChatClient{}, fmt.Errorf("read .env: %w", err)
		}
		return adminChatClientFromEnv(os.Getenv)
	})
}

func adminChatClientFromEnv(getenv func(string) string) (adminChatClient, error) {
	key := strings.TrimSpace(getenv("VIBE_API_KEY"))
	if key == "" {
		return adminChatClient{}, errors.New("VIBE_API_KEY is required")
	}
	base := strings.TrimSpace(getenv("VIBE_API_BASE_URL"))
	if base == "" {
		base = defaultAPIBaseURL
	}
	client, err := NewVibeClient(base, key)
	if err != nil {
		return adminChatClient{}, err
	}
	botID := int64(0)
	if raw := strings.TrimSpace(getenv("VIBE_BOT_ID")); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			return adminChatClient{}, errors.New("VIBE_BOT_ID must be a positive integer")
		}
		botID = id
	}
	if botID == 0 {
		statePath := strings.TrimSpace(getenv("VIBE_STATE_PATH"))
		if statePath == "" {
			statePath = defaultStatePath
		}
		id, err := readBotID(statePath)
		if err != nil {
			return adminChatClient{}, fmt.Errorf("read bot id from %s: %w", statePath, err)
		}
		botID = id
	}
	if botID <= 0 {
		return adminChatClient{}, errors.New("bot id is unknown: set VIBE_BOT_ID or run the bridge once so bot-state.json is written")
	}
	return adminChatClient{client: client, botID: botID, base: base}, nil
}

func runAdminChatCommandWith(args []string, stdout, stderr io.Writer, newClient func() (adminChatClient, error)) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, adminChatUsage)
		return 2
	}
	switch args[0] {
	case "create":
		return runAdminChatCreate(args[1:], stdout, stderr, newClient)
	case "add-users":
		return runAdminChatAddUsers(args[1:], stdout, stderr, newClient)
	case "users":
		return runAdminChatUsers(args[1:], stdout, stderr, newClient)
	case "show":
		return runAdminChatShow(args[1:], stdout, stderr, newClient)
	default:
		fmt.Fprintf(stderr, "admin-chat: unknown subcommand %q\n%s\n", args[0], adminChatUsage)
		return 2
	}
}

func runAdminChatCreate(args []string, stdout, stderr io.Writer, newClient func() (adminChatClient, error)) int {
	fs := flag.NewFlagSet("admin-chat create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	title := fs.String("title", "", "chat title (required)")
	description := fs.String("description", "", "chat description")
	color := fs.String("color", "", "chat color name (for example AZURE)")
	avatar := fs.String("avatar", "", "chat avatar URL")
	users := fs.String("users", "", "comma/space separated user IDs to add")
	owner := fs.Int64("owner", 0, "owner user ID (default: the bot owns the chat)")
	message := fs.String("message", "", "first message in the chat")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || strings.TrimSpace(*title) == "" {
		fmt.Fprintln(stderr, "usage: bridge admin-chat create -title TITLE [-description TEXT] [-color COLOR] [-avatar URL] [-users ID,ID,...] [-owner USER_ID] [-message TEXT]")
		return 2
	}
	if *owner < 0 {
		fmt.Fprintln(stderr, "admin-chat create: -owner must be a positive user ID")
		return 2
	}
	ids, err := parseIDList(*users)
	if err != nil {
		fmt.Fprintf(stderr, "admin-chat create: -users: %v\n", err)
		return 2
	}
	ac, err := newClient()
	if err != nil {
		fmt.Fprintf(stderr, "admin-chat create: %v\n", err)
		return 2
	}
	chat, warning, err := ac.client.CreateChat(context.Background(), ac.botID, ChatCreateFields{
		Title:       strings.TrimSpace(*title),
		Description: strings.TrimSpace(*description),
		Color:       strings.TrimSpace(*color),
		Avatar:      strings.TrimSpace(*avatar),
		UserIDs:     ids,
		OwnerID:     *owner,
		Message:     strings.TrimSpace(*message),
	})
	if err != nil {
		fmt.Fprintf(stderr, "admin-chat create: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Создан групповой чат: dialogId=%s\n", chat.DialogID)
	if chat.ID > 0 {
		fmt.Fprintf(stdout, "ID чата: %d\n", chat.ID)
	}
	if chat.Name != "" {
		fmt.Fprintf(stdout, "Название: %s\n", chat.Name)
	}
	if chat.Owner > 0 {
		fmt.Fprintf(stdout, "Владелец: %d\n", chat.Owner)
	}
	if warning != nil {
		printChatUsersWarning(stdout, warning)
	}
	fmt.Fprintf(stdout, "\nУкажите в .env:\nADMIN_DIALOG_ID=%s\n", chat.DialogID)
	fmt.Fprintf(stdout, "Добавить сотрудников: bridge admin-chat add-users -dialog %s -users 1,2\n", chat.DialogID)
	fmt.Fprintf(stdout, "Проверить состав: bridge admin-chat users -dialog %s\n", chat.DialogID)
	return 0
}

func runAdminChatAddUsers(args []string, stdout, stderr io.Writer, newClient func() (adminChatClient, error)) int {
	fs := flag.NewFlagSet("admin-chat add-users", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dialog := fs.String("dialog", "", "group chat dialogId (chatXXX)")
	users := fs.String("users", "", "comma/space separated user IDs (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || strings.TrimSpace(*dialog) == "" || strings.TrimSpace(*users) == "" {
		fmt.Fprintln(stderr, "usage: bridge admin-chat add-users -dialog chatN -users ID,ID,...")
		return 2
	}
	ids, err := parseIDList(*users)
	if err != nil {
		fmt.Fprintf(stderr, "admin-chat add-users: -users: %v\n", err)
		return 2
	}
	if len(ids) == 0 {
		fmt.Fprintln(stderr, "admin-chat add-users: at least one user ID is required")
		return 2
	}
	ac, err := newClient()
	if err != nil {
		fmt.Fprintf(stderr, "admin-chat add-users: %v\n", err)
		return 2
	}
	dialogID := strings.TrimSpace(*dialog)
	res, err := ac.client.AddChatUsers(context.Background(), ac.botID, dialogID, ids)
	if err != nil {
		fmt.Fprintf(stderr, "admin-chat add-users: %v\n", err)
		return 1
	}
	if res.Warning != nil {
		printChatUsersWarning(stdout, res.Warning)
		fmt.Fprintf(stdout, "Состав не подтверждён. Проверьте участников: bridge admin-chat users -dialog %s\n", dialogID)
		return 1
	}
	fmt.Fprintf(stdout, "Запрос на добавление принят (data.result=%v). Отсутствие warning не доказывает, что добавлены все; проверьте состав: bridge admin-chat users -dialog %s\n", res.Result, dialogID)
	return 0
}

func runAdminChatUsers(args []string, stdout, stderr io.Writer, newClient func() (adminChatClient, error)) int {
	fs := flag.NewFlagSet("admin-chat users", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dialog := fs.String("dialog", "", "group chat dialogId (chatXXX)")
	limit := fs.Int("limit", 200, "maximum participants to list (1-200)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || strings.TrimSpace(*dialog) == "" || *limit < 1 || *limit > 200 {
		fmt.Fprintln(stderr, "usage: bridge admin-chat users -dialog chatN [-limit 200]  (limit 1-200)")
		return 2
	}
	ac, err := newClient()
	if err != nil {
		fmt.Fprintf(stderr, "admin-chat users: %v\n", err)
		return 2
	}
	dialogID := strings.TrimSpace(*dialog)
	users, err := ac.client.ListChatUsers(context.Background(), ac.botID, dialogID, *limit)
	if err != nil {
		fmt.Fprintf(stderr, "admin-chat users: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Участники чата %s (%d):\n", dialogID, len(users))
	for _, u := range users {
		flags := make([]string, 0, 3)
		if u.Bot {
			flags = append(flags, "bot")
		}
		if u.Extranet {
			flags = append(flags, "extranet")
		}
		if u.Type != "" && u.Type != "user" && u.Type != "bot" {
			flags = append(flags, "type="+u.Type)
		}
		flags = append(flags, fmt.Sprintf("active=%v", u.Active))
		fmt.Fprintf(stdout, "- id=%d name=%q %s\n", u.ID, u.Name, strings.Join(flags, " "))
	}
	return 0
}

func runAdminChatShow(args []string, stdout, stderr io.Writer, newClient func() (adminChatClient, error)) int {
	fs := flag.NewFlagSet("admin-chat show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dialog := fs.String("dialog", "", "group chat dialogId (chatXXX)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || strings.TrimSpace(*dialog) == "" {
		fmt.Fprintln(stderr, "usage: bridge admin-chat show -dialog chatN")
		return 2
	}
	ac, err := newClient()
	if err != nil {
		fmt.Fprintf(stderr, "admin-chat show: %v\n", err)
		return 2
	}
	chat, err := ac.client.GetChat(context.Background(), ac.botID, strings.TrimSpace(*dialog))
	if err != nil {
		fmt.Fprintf(stderr, "admin-chat show: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "dialogId=%s\n", chat.DialogID)
	fmt.Fprintf(stdout, "name=%s\n", chat.Name)
	if chat.Description != "" {
		fmt.Fprintf(stdout, "description=%s\n", chat.Description)
	}
	fmt.Fprintf(stdout, "id=%d owner=%d type=%s role=%s userCounter=%d\n", chat.ID, chat.Owner, chat.Type, chat.Role, chat.UserCounter)
	if len(chat.Permissions) > 0 {
		keys := make([]string, 0, len(chat.Permissions))
		for k := range chat.Permissions {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, k+"="+chat.Permissions[k])
		}
		fmt.Fprintf(stdout, "permissions: %s\n", strings.Join(parts, ", "))
	}
	return 0
}

func printChatUsersWarning(w io.Writer, warning *ChatUsersWarning) {
	if warning == nil {
		return
	}
	fmt.Fprintf(w, "ВНИМАНИЕ: не все пользователи добавлены (код %s): %s\n", warning.Code, warning.Message)
	if len(warning.NotAdded) > 0 {
		ids := make([]string, 0, len(warning.NotAdded))
		for _, id := range warning.NotAdded {
			ids = append(ids, strconv.FormatInt(id, 10))
		}
		fmt.Fprintf(w, "Не добавлены: %s\n", strings.Join(ids, ", "))
	}
	fmt.Fprintf(w, "Добавлено хотя бы: %d\n", warning.AddedAtLeast)
}

// parseIDList parses comma/semicolon/whitespace separated positive user IDs.
func parseIDList(raw string) ([]int64, error) {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || unicode.IsSpace(r)
	})
	if len(fields) == 0 {
		return nil, nil
	}
	ids := make([]int64, 0, len(fields))
	for _, f := range fields {
		id, err := strconv.ParseInt(f, 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("invalid user ID %q: must be a positive integer", f)
		}
		ids = append(ids, id)
	}
	return normalizePositiveIDs(ids)
}
