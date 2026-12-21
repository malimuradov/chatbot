package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVibeClientCreateChatGroup(t *testing.T) {
	const apiKey = "test-api-key-group"
	var gotMethod, gotPath, gotKey string
	var gotBody struct {
		Fields ChatCreateFields `json:"fields"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotKey = r.Method, r.URL.Path, r.Header.Get("X-Api-Key")
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true,"data":{"chat":{"id":3555,"dialogId":"chat3555","name":"Уведомления бота","description":"Админ-чат","owner":42,"type":"chat","color":"#4ba984","permissions":{"manageUsersAdd":"member"}},"users":[{"id":42,"name":"Бот","bot":true}]}}`)
	}))
	defer srv.Close()

	client, err := NewVibeClient(srv.URL, apiKey)
	if err != nil {
		t.Fatalf("NewVibeClient: %v", err)
	}
	chat, warning, err := client.CreateChat(context.Background(), 560395, ChatCreateFields{
		Title:       "Уведомления бота",
		Description: "Админ-чат",
		Color:       "AZURE",
		UserIDs:     []int64{11, 11, 5},
		Message:     "Чат создан",
	})
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	if warning != nil {
		t.Fatalf("unexpected warning: %+v", warning)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/bots/560395/chats" || gotKey != apiKey {
		t.Fatalf("request = %s %s key=%q", gotMethod, gotPath, gotKey)
	}
	if gotBody.Fields.Title != "Уведомления бота" || gotBody.Fields.Color != "AZURE" || gotBody.Fields.Message != "Чат создан" {
		t.Fatalf("fields = %+v", gotBody.Fields)
	}
	if len(gotBody.Fields.UserIDs) != 2 || gotBody.Fields.UserIDs[0] != 11 || gotBody.Fields.UserIDs[1] != 5 {
		t.Fatalf("userIds = %v, want de-duplicated [11 5]", gotBody.Fields.UserIDs)
	}
	if chat.DialogID != "chat3555" || chat.ID != 3555 || chat.Owner != 42 || chat.Name != "Уведомления бота" {
		t.Fatalf("chat = %+v", chat)
	}
}

func TestVibeClientAddChatUsersReportsWarning(t *testing.T) {
	const apiKey = "test-api-key-users"
	var gotPath string
	var gotBody struct {
		UserIDs []int64 `json:"userIds"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		if r.Header.Get("X-Api-Key") != apiKey {
			t.Errorf("missing api key")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true,"data":{"result":true},"warning":{"code":"USERS_NOT_ADDED","message":"1 of 2 not added","notAdded":[27],"addedAtLeast":1}}`)
	}))
	defer srv.Close()

	client, err := NewVibeClient(srv.URL, apiKey)
	if err != nil {
		t.Fatal(err)
	}
	res, err := client.AddChatUsers(context.Background(), 42, "chat3555", []int64{5, 27})
	if err != nil {
		t.Fatalf("AddChatUsers: %v", err)
	}
	if gotPath != "/v1/bots/42/chats/chat3555/users" {
		t.Fatalf("path = %q", gotPath)
	}
	if len(gotBody.UserIDs) != 2 || gotBody.UserIDs[0] != 5 || gotBody.UserIDs[1] != 27 {
		t.Fatalf("userIds = %v", gotBody.UserIDs)
	}
	if !res.Result || res.Warning == nil || res.Warning.Code != "USERS_NOT_ADDED" ||
		len(res.Warning.NotAdded) != 1 || res.Warning.NotAdded[0] != 27 || res.Warning.AddedAtLeast != 1 {
		t.Fatalf("result = %+v warning=%+v", res, res.Warning)
	}
}

func TestVibeClientListChatUsersAndGetChat(t *testing.T) {
	const apiKey = "test-api-key-list"
	var gotUsersPath, gotLimit, gotChatPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != apiKey {
			t.Errorf("missing api key")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/bots/42/chats/chat777/users":
			gotUsersPath = r.URL.Path
			gotLimit = r.URL.Query().Get("limit")
			_, _ = io.WriteString(w, `{"success":true,"data":[{"id":42,"name":"Бот","active":true,"bot":true,"type":"bot"},{"id":11,"name":"Дмитрий","active":true,"type":"user"}]}`)
		case "/v1/bots/42/chats/chat777":
			gotChatPath = r.URL.Path
			_, _ = io.WriteString(w, `{"success":true,"data":{"chat":{"id":777,"dialogId":"chat777","name":"Админ-чат","description":"desc","owner":42,"role":"owner","type":"chat","userCounter":2,"permissions":{"manageUsersAdd":"member","manageSettings":"owner"}}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewVibeClient(srv.URL, apiKey)
	if err != nil {
		t.Fatal(err)
	}
	users, err := client.ListChatUsers(context.Background(), 42, "chat777", 100)
	if err != nil {
		t.Fatalf("ListChatUsers: %v", err)
	}
	if gotUsersPath != "/v1/bots/42/chats/chat777/users" || gotLimit != "100" {
		t.Fatalf("users request = %q limit=%q", gotUsersPath, gotLimit)
	}
	if len(users) != 2 || users[0].ID != 42 || !users[0].Bot || users[1].ID != 11 || users[1].Name != "Дмитрий" {
		t.Fatalf("users = %+v", users)
	}

	chat, err := client.GetChat(context.Background(), 42, "chat777")
	if err != nil {
		t.Fatalf("GetChat: %v", err)
	}
	if gotChatPath != "/v1/bots/42/chats/chat777" || chat.DialogID != "chat777" || chat.Role != "owner" ||
		chat.UserCounter != 2 || chat.Permissions["manageUsersAdd"] != "member" {
		t.Fatalf("chat = %+v path=%q", chat, gotChatPath)
	}
}

func TestAdminChatCLIUsageAndIDParsing(t *testing.T) {
	var out, errOut bytes.Buffer
	called := false
	newClient := func() (adminChatClient, error) {
		called = true
		return adminChatClient{}, nil
	}
	if code := runAdminChatCommandWith(nil, &out, &errOut, newClient); code != 2 {
		t.Fatalf("no args exit = %d, want 2", code)
	}
	if code := runAdminChatCommandWith([]string{"create", "-users", "5,bad"}, &out, &errOut, newClient); code != 2 {
		t.Fatalf("invalid user ID exit = %d, want 2", code)
	}
	if called {
		t.Fatal("invalid arguments called the client factory")
	}
	if code := runAdminChatCommandWith([]string{"add-users", "-dialog", "chat1", "-users", "5"}, &out, &errOut, func() (adminChatClient, error) {
		called = true
		return adminChatClient{}, errors.New("no client in test")
	}); code != 2 {
		t.Fatalf("client setup error exit = %d, want 2", code)
	}
	if !called {
		t.Fatal("valid add-users arguments did not reach the client factory")
	}
	ids, err := parseIDList(" 5, 27;5  11 ")
	if err != nil {
		t.Fatalf("parseIDList: %v", err)
	}
	if len(ids) != 3 || ids[0] != 5 || ids[1] != 27 || ids[2] != 11 {
		t.Fatalf("ids = %v, want [5 27 11]", ids)
	}
	if _, err := parseIDList("0"); err == nil {
		t.Fatal("parseIDList accepted 0")
	}
	if _, err := chatDialogPathID("chat1/users"); err == nil {
		t.Fatal("chatDialogPathID accepted a path separator")
	}
}

func TestAdminChatCLICreateAndAddUsers(t *testing.T) {
	const apiKey = "test-api-key-cli"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != apiKey {
			t.Errorf("missing api key")
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/bots/560395/chats":
			_, _ = io.WriteString(w, `{"success":true,"data":{"chat":{"id":9001,"dialogId":"chat9001","name":"Админ-уведомления","owner":560395,"type":"chat"},"users":[{"id":560395}]}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/bots/560395/chats/chat9001/users":
			_, _ = io.WriteString(w, `{"success":true,"data":{"result":true},"warning":{"code":"USERS_NOT_ADDED","message":"not added","notAdded":[27],"addedAtLeast":1}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewVibeClient(srv.URL, apiKey)
	if err != nil {
		t.Fatal(err)
	}
	newClient := func() (adminChatClient, error) {
		return adminChatClient{client: client, botID: 560395}, nil
	}

	var out, errOut bytes.Buffer
	code := runAdminChatCommandWith([]string{
		"create", "-title", "Админ-уведомления", "-description", "Тестовый режим",
		"-users", "11", "-message", "Чат создан",
	}, &out, &errOut, newClient)
	if code != 0 {
		t.Fatalf("create exit = %d, err=%q", code, errOut.String())
	}
	for _, want := range []string{"dialogId=chat9001", "ADMIN_DIALOG_ID=chat9001", "bridge admin-chat add-users -dialog chat9001"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("create output missing %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String()+errOut.String(), apiKey) {
		t.Fatal("CLI output leaked the API key")
	}

	out.Reset()
	errOut.Reset()
	code = runAdminChatCommandWith([]string{"add-users", "-dialog", "chat9001", "-users", "5,27"}, &out, &errOut, newClient)
	if code != 1 {
		t.Fatalf("add-users with warning exit = %d, want 1; out=%q err=%q", code, out.String(), errOut.String())
	}
	for _, want := range []string{"USERS_NOT_ADDED", "Не добавлены: 27", "Добавлено хотя бы: 1"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("add-users output missing %q:\n%s", want, out.String())
		}
	}
}
