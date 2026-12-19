package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	chatbotAddr = "127.0.0.1:18080"
	catalogAddr = "127.0.0.1:18090"

	maxLogLines = 600
	defaultWait = 25 * time.Second
)

var (
	errAlreadyRunning = errors.New("уже запущен")
	errNotRunning     = errors.New("уже остановлен")
	healthClient      = &http.Client{Timeout: 1500 * time.Millisecond}
)

// logSink stores the tail of a service log in memory and appends every line
// to a file. Secrets are never written here by the panel itself.
type logSink struct {
	mu       sync.Mutex
	file     *os.File
	lines    []string
	pending  string
	maxLines int
}

func newLogSink(path string) (*logSink, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	return &logSink{file: f, maxLines: maxLogLines}, nil
}

func (l *logSink) Write(p []byte) (int, error) {
	if l == nil {
		return len(p), nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		_, _ = l.file.Write(p)
	}
	l.pending += string(p)
	for {
		idx := strings.IndexByte(l.pending, '\n')
		if idx < 0 {
			break
		}
		l.appendLocked(l.pending[:idx])
		l.pending = l.pending[idx+1:]
	}
	if len(l.pending) > 4096 {
		l.appendLocked(l.pending[:4096] + "…")
		l.pending = l.pending[4096:]
	}
	return len(p), nil
}

func (l *logSink) appendLocked(line string) {
	line = strings.TrimRight(line, "\r")
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	if len(line) > 4000 {
		line = line[:4000] + "…"
	}
	l.lines = append(l.lines, line)
	if len(l.lines) > l.maxLines {
		l.lines = l.lines[len(l.lines)-l.maxLines:]
	}
}

func (l *logSink) WriteLine(line string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.appendLocked(line)
	if l.file != nil {
		_, _ = l.file.WriteString(line + "\n")
	}
}

func (l *logSink) Tail(n int) string {
	if l == nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	lines := l.lines
	if l.pending != "" {
		tail := append([]string(nil), lines...)
		tail = append(tail, strings.TrimRight(l.pending, "\r"))
		lines = tail
	}
	if n <= 0 || n > len(lines) {
		n = len(lines)
	}
	if n == 0 {
		return ""
	}
	return strings.Join(lines[len(lines)-n:], "\n")
}

func (l *logSink) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pending != "" {
		l.appendLocked(l.pending)
		l.pending = ""
	}
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}

type serviceDef struct {
	Name        string
	Title       string
	Description string
	Address     string
	HealthURL   string
	Port        int
	Image       string
	WorkDir     string
	Command     []string
	Env         map[string]string
}

type service struct {
	def serviceDef

	mu        sync.Mutex
	cmd       *exec.Cmd
	done      chan struct{}
	pid       int
	managed   bool
	stopping  bool
	startedAt time.Time
	lastExit  string
	sink      *logSink
}

type Manager struct {
	root   string
	logDir string

	opMu     sync.Mutex
	mu       sync.RWMutex
	order    []string
	services map[string]*service
}

type ServiceStatus struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Address     string `json:"address,omitempty"`
	Running     bool   `json:"running"`
	Healthy     bool   `json:"healthy"`
	Managed     bool   `json:"managed"`
	PID         int    `json:"pid,omitempty"`
	UptimeSec   int64  `json:"uptime_sec,omitempty"`
	Error       string `json:"error,omitempty"`
	LastLog     string `json:"last_log,omitempty"`
}

type ConfigStatus struct {
	Root          string `json:"root"`
	ChatbotBinary bool   `json:"chatbot_binary"`
	CatalogBinary bool   `json:"catalog_binary"`
	BridgeBinary  bool   `json:"bridge_binary"`
	Bundle        bool   `json:"bundle"`
	CatalogCSV    bool   `json:"catalog_csv"`
	BridgeEnv     bool   `json:"bridge_env"`
	VibeAPIKey    bool   `json:"vibe_api_key"`
	BazonEnabled  bool   `json:"bazon_enabled"`
	BazonMode     string `json:"bazon_mode"`
	BitrixBotID   int    `json:"bitrix_bot_id,omitempty"`
	BridgeRules   bool   `json:"bridge_rules"`
}

type StatusResponse struct {
	OK        bool            `json:"ok"`
	Root      string          `json:"root"`
	PanelAddr string          `json:"panel_addr"`
	CheckedAt string          `json:"checked_at"`
	Services  []ServiceStatus `json:"services"`
	Config    ConfigStatus    `json:"config"`
}

type ActionResult struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

type ActionResponse struct {
	OK      bool           `json:"ok"`
	Message string         `json:"message"`
	Results []ActionResult `json:"results"`
	Status  StatusResponse `json:"status"`
}

type AskResult struct {
	OK     bool   `json:"ok"`
	Source string `json:"source,omitempty"`
	Answer string `json:"answer,omitempty"`
	Raw    string `json:"raw,omitempty"`
	Error  string `json:"error,omitempty"`
}

func newManager(root string) (*Manager, error) {
	logDir := filepath.Join(root, "panel", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return nil, err
	}
	dir := func(parts ...string) string {
		return filepath.Join(append([]string{root}, parts...)...)
	}
	exe := func(parts ...string) string {
		return filepath.Join(append(append([]string{root}, parts[:len(parts)-1]...), parts[len(parts)-1])...)
	}

	defs := []serviceDef{
		{
			Name:        "chatbot",
			Title:       "Chatbot",
			Description: "Локальный рантайм ответов (/chat). В панели запускается с mock-провайдером, поэтому работает без внешнего API.",
			Address:     chatbotAddr,
			HealthURL:   "http://" + chatbotAddr + "/healthz",
			Port:        18080,
			Image:       "chatbot.exe",
			WorkDir:     root,
			Command:     []string{exe("build", "chatbot.exe"), "-config", "bot.yaml"},
			Env: map[string]string{
				"BOT_LLM_PROVIDER":        "mock",
				"BOT_EMBEDDINGS_PROVIDER": "mock",
				"BOT_HTTP_ADDR":           chatbotAddr,
				"BOT_BUNDLE_PATH":         dir("build", "bundle.reab"),
				"BOT_RATE_LIMIT_ENABLED":  "false",
				// Do not let channel tokens from the shell turn the local bot into
				// a Telegram/WhatsApp/Max client.
				"TELEGRAM_BOT_TOKEN":      "",
				"TELEGRAM_WEBHOOK_SECRET": "",
				"WHATSAPP_ACCESS_TOKEN":   "",
				"WHATSAPP_APP_SECRET":     "",
				"WHATSAPP_VERIFY_TOKEN":   "",
				"MAX_BOT_TOKEN":           "",
			},
		},
		{
			Name:        "catalog",
			Title:       "Каталог запчастей",
			Description: "Локальный read-only сервис каталога (/v1/lookup), загружает CSV в память.",
			Address:     catalogAddr,
			HealthURL:   "http://" + catalogAddr + "/healthz",
			Port:        18090,
			Image:       "catalog.exe",
			WorkDir:     dir("catalog"),
			Command:     []string{exe("catalog", "catalog.exe")},
			Env: map[string]string{
				"CATALOG_ADDR": catalogAddr,
				"CATALOG_CSV":  dir("catalog_14-12-26_12-19.csv"),
				"CATALOG_DICT": dir("catalog", "data", "colloquial.json"),
			},
		},
		{
			Name:        "bridge",
			Title:       "Мост Битрикс24",
			Description: "Опрашивает VibeCode API, применяет правила и отвечает в Битрикс24. Настройки читает из bridge/.env.",
			Address:     "VibeCode API / Bitrix24",
			Image:       "bridge.exe",
			WorkDir:     dir("bridge"),
			Command:     []string{exe("bridge", "bridge.exe")},
		},
	}

	m := &Manager{
		root:     root,
		logDir:   logDir,
		order:    make([]string, 0, len(defs)),
		services: make(map[string]*service, len(defs)),
	}
	for _, d := range defs {
		m.order = append(m.order, d.Name)
		m.services[d.Name] = &service{def: d}
	}
	return m, nil
}

func (m *Manager) targetList(name string) ([]string, bool) {
	if name == "all" {
		return append([]string(nil), m.order...), true
	}
	if _, ok := m.services[name]; !ok {
		return nil, false
	}
	return []string{name}, true
}

func (m *Manager) Do(name, action string) ActionResponse {
	resp := ActionResponse{OK: true, Results: []ActionResult{}}
	targets, ok := m.targetList(name)
	if !ok {
		resp.OK = false
		resp.Message = "неизвестный сервис"
		resp.Status = m.Status("")
		return resp
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	runOne := func(n, act string) ActionResult {
		s := m.services[n]
		var err error
		switch act {
		case "start":
			err = m.startOne(s)
		case "stop":
			_, err = m.stopOne(s)
		case "restart":
			_, stopErr := m.stopOne(s)
			if stopErr != nil {
				err = stopErr
			} else {
				err = m.startOne(s)
			}
		default:
			err = fmt.Errorf("неизвестное действие %q", act)
		}
		res := ActionResult{Name: n, OK: true}
		switch {
		case err == nil:
			switch act {
			case "start":
				res.Message = "запущен"
			case "stop":
				res.Message = "остановлен"
			case "restart":
				res.Message = "перезапущен"
			}
		case errors.Is(err, errAlreadyRunning):
			res.Message = "уже запущен"
		case errors.Is(err, errNotRunning):
			res.Message = "уже остановлен"
		default:
			res.OK = false
			res.Message = err.Error()
		}
		title := s.def.Title
		if res.OK {
			resp.Results = append(resp.Results, ActionResult{Name: n, OK: true, Message: title + ": " + res.Message})
		} else {
			resp.Results = append(resp.Results, ActionResult{Name: n, OK: false, Message: title + ": " + res.Message})
			resp.OK = false
		}
		return res
	}

	switch action {
	case "start":
		for _, n := range targets {
			runOne(n, "start")
		}
	case "stop":
		for i := len(targets) - 1; i >= 0; i-- {
			runOne(targets[i], "stop")
		}
	case "restart":
		if name == "all" {
			for i := len(targets) - 1; i >= 0; i-- {
				runOne(targets[i], "stop")
			}
			for _, n := range targets {
				runOne(n, "start")
			}
		} else {
			runOne(targets[0], "restart")
		}
	default:
		resp.OK = false
		resp.Message = "неизвестное действие"
		resp.Status = m.Status("")
		return resp
	}

	parts := make([]string, 0, len(resp.Results))
	for _, r := range resp.Results {
		parts = append(parts, r.Message)
	}
	resp.Message = strings.Join(parts, "; ")
	resp.Status = m.Status("")
	return resp
}

func (m *Manager) startOne(s *service) error {
	if m.serviceRunning(s) {
		return errAlreadyRunning
	}
	exe := s.def.Command[0]
	if _, err := os.Stat(exe); err != nil {
		return fmt.Errorf("не найден исполняемый файл %s: %w", exe, err)
	}

	sinkPath := filepath.Join(m.logDir, s.def.Name+".log")
	sink, err := newLogSink(sinkPath)
	if err != nil {
		return fmt.Errorf("открыть лог %s: %w", sinkPath, err)
	}
	cmd := exec.Command(s.def.Command[0], s.def.Command[1:]...)
	cmd.Dir = s.def.WorkDir
	cmd.Env = mergeEnv(os.Environ(), s.def.Env)
	hideWindow(cmd)
	cmd.Stdout = sink
	cmd.Stderr = sink

	sink.WriteLine(fmt.Sprintf("[panel] запуск: %s", strings.Join(s.def.Command, " ")))
	if err := cmd.Start(); err != nil {
		sink.WriteLine("[panel] ошибка запуска: " + err.Error())
		sink.Close()
		return fmt.Errorf("запуск: %w", err)
	}

	done := make(chan struct{})
	s.mu.Lock()
	s.cmd = cmd
	s.done = done
	s.pid = cmd.Process.Pid
	s.managed = true
	s.stopping = false
	s.startedAt = time.Now()
	s.lastExit = ""
	s.sink = sink
	s.mu.Unlock()

	go func() {
		waitErr := cmd.Wait()
		sink.WriteLine(fmt.Sprintf("[panel] процесс PID %d завершён", cmd.Process.Pid))
		sink.Close()
		s.mu.Lock()
		if s.cmd == cmd {
			s.cmd = nil
			s.done = nil
			s.pid = 0
			s.managed = false
			s.startedAt = time.Time{}
			if s.stopping {
				s.lastExit = ""
			} else if waitErr != nil {
				s.lastExit = "процесс завершился: " + waitErr.Error()
			} else {
				s.lastExit = "процесс завершился"
			}
			s.stopping = false
		}
		s.mu.Unlock()
		close(done)
	}()

	if err := m.waitReady(s, done); err != nil {
		return err
	}
	return nil
}

func (m *Manager) waitReady(s *service, done <-chan struct{}) error {
	if s.def.HealthURL == "" {
		select {
		case <-done:
			return errors.New(m.exitMessage(s))
		case <-time.After(1200 * time.Millisecond):
			return nil
		}
	}
	deadline := time.Now().Add(defaultWait)
	for {
		if ok, _ := checkHealth(s.def.HealthURL); ok {
			return nil
		}
		select {
		case <-done:
			return errors.New(m.exitMessage(s))
		case <-time.After(250 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("не дождались ответа /healthz (%s); смотрите лог сервиса", s.def.Address)
		}
	}
}

func (m *Manager) exitMessage(s *service) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastExit != "" {
		return s.lastExit
	}
	return "процесс завершился"
}

func (m *Manager) stopOne(s *service) (bool, error) {
	s.mu.Lock()
	cmd := s.cmd
	done := s.done
	pid := s.pid
	sink := s.sink
	if cmd != nil {
		s.stopping = true
	}
	s.mu.Unlock()

	if cmd != nil {
		if sink != nil {
			sink.WriteLine("[panel] остановка")
		}
		_ = killTree(pid)
		_ = cmd.Process.Kill()
		select {
		case <-done:
			return true, nil
		case <-time.After(6 * time.Second):
			_ = killTree(pid)
			return true, fmt.Errorf("процесс PID %d не завершился за 6 секунд", pid)
		}
	}

	extPID := m.externalPID(s.def)
	if extPID == 0 {
		if s.def.HealthURL != "" {
			if ok, _ := checkHealth(s.def.HealthURL); ok {
				return false, fmt.Errorf("сервис отвечает на %s, но его PID не найден (запущен вне панели?)", s.def.HealthURL)
			}
		}
		return false, errNotRunning
	}
	if sink != nil {
		sink.WriteLine(fmt.Sprintf("[panel] остановка внешнего процесса PID %d", extPID))
	}
	if err := killTree(extPID); err != nil {
		return false, err
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !m.externalAlive(s.def) {
			return true, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false, fmt.Errorf("процесс PID %d не завершился", extPID)
}

func (m *Manager) serviceRunning(s *service) bool {
	s.mu.Lock()
	managed := s.cmd != nil
	s.mu.Unlock()
	if managed {
		return true
	}
	if s.def.HealthURL != "" {
		if ok, _ := checkHealth(s.def.HealthURL); ok {
			return true
		}
	}
	return m.externalPID(s.def) > 0
}

func (m *Manager) externalAlive(def serviceDef) bool {
	if def.HealthURL != "" {
		if ok, _ := checkHealth(def.HealthURL); ok {
			return true
		}
	}
	return m.externalPID(def) > 0
}

func (m *Manager) externalPID(def serviceDef) int {
	if def.Port > 0 {
		return discoverPortPID(def.Port)
	}
	if def.Image != "" {
		return discoverImagePID(def.Image)
	}
	return 0
}

func (m *Manager) Status(panelAddr string) StatusResponse {
	resp := StatusResponse{
		OK:        true,
		Root:      m.root,
		PanelAddr: panelAddr,
		CheckedAt: time.Now().Format(time.RFC3339),
		Config:    m.configStatus(),
	}
	for _, name := range m.order {
		resp.Services = append(resp.Services, m.statusOne(m.services[name]))
	}
	return resp
}

func (m *Manager) statusOne(s *service) ServiceStatus {
	st := ServiceStatus{
		Name:        s.def.Name,
		Title:       s.def.Title,
		Description: s.def.Description,
		Address:     s.def.Address,
	}

	s.mu.Lock()
	cmd := s.cmd
	pid := s.pid
	managed := s.managed && cmd != nil
	startedAt := s.startedAt
	lastExit := s.lastExit
	sink := s.sink
	s.mu.Unlock()

	st.Managed = managed
	if managed {
		st.PID = pid
		if !startedAt.IsZero() {
			st.UptimeSec = int64(time.Since(startedAt).Seconds())
		}
	} else if ext := m.externalPID(s.def); ext > 0 {
		st.PID = ext
	}

	healthy := false
	if s.def.HealthURL != "" {
		ok, err := checkHealth(s.def.HealthURL)
		healthy = ok
		if !ok && st.PID > 0 {
			st.Error = "запущен, но /healthz не отвечает"
			if err != nil && !managed {
				st.Error = "запущен, но /healthz не отвечает"
			}
		}
	} else {
		healthy = st.PID > 0
	}

	st.Running = st.PID > 0 || healthy
	st.Healthy = healthy
	if !st.Running && lastExit != "" {
		st.Error = lastExit
	}
	if line := lastLine(sink); line != "" {
		st.LastLog = line
	}
	return st
}

func lastLine(sink *logSink) string {
	tail := sink.Tail(1)
	return tail
}

func (m *Manager) Logs(name string, lines int) (string, bool) {
	if _, ok := m.services[name]; !ok {
		return "", false
	}
	if lines <= 0 || lines > maxLogLines {
		lines = 300
	}
	s := m.services[name]
	s.mu.Lock()
	sink := s.sink
	s.mu.Unlock()
	if sink == nil {
		return "Сервис ещё не запускался через панель: логов пока нет.", true
	}
	text := sink.Tail(lines)
	if strings.TrimSpace(text) == "" {
		return "(лог пуст)", true
	}
	return text, true
}

func (m *Manager) configStatus() ConfigStatus {
	exists := func(parts ...string) bool {
		p := filepath.Join(append([]string{m.root}, parts...)...)
		st, err := os.Stat(p)
		return err == nil && !st.IsDir()
	}
	cfg := ConfigStatus{
		Root:          m.root,
		ChatbotBinary: exists("build", "chatbot.exe"),
		CatalogBinary: exists("catalog", "catalog.exe"),
		BridgeBinary:  exists("bridge", "bridge.exe"),
		Bundle:        exists("build", "bundle.reab"),
		CatalogCSV:    exists("catalog_14-12-26_12-19.csv"),
		BridgeRules:   exists("bridge", "rules", "rules.json"),
		BridgeEnv:     exists("bridge", ".env"),
		BazonMode:     "readonly",
	}
	env := readEnvFile(filepath.Join(m.root, "bridge", ".env"))
	if env["VIBE_API_KEY"] != "" {
		cfg.VibeAPIKey = true
	}
	if env["BAZON_TOKEN"] != "" {
		cfg.BazonEnabled = true
	}
	if mode := strings.TrimSpace(env["BAZON_MODE"]); mode != "" {
		cfg.BazonMode = mode
	}
	if cfg.BazonMode == "" {
		cfg.BazonMode = "readonly"
	}
	var state struct {
		BotID int `json:"botId"`
	}
	if raw, err := os.ReadFile(filepath.Join(m.root, "bridge", "bot-state.json")); err == nil {
		_ = json.Unmarshal(raw, &state)
		cfg.BitrixBotID = state.BotID
	}
	return cfg
}

func readEnvFile(path string) map[string]string {
	out := map[string]string{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if len(value) >= 2 && ((value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'')) {
			value = value[1 : len(value)-1]
		}
		out[key] = value
	}
	return out
}

func mergeEnv(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return append([]string(nil), base...)
	}
	byKey := make(map[string]string, len(base)+len(overrides))
	keys := make([]string, 0, len(base)+len(overrides))
	put := func(k, v string) {
		up := strings.ToUpper(k)
		if _, exists := byKey[up]; !exists {
			keys = append(keys, up)
		}
		byKey[up] = k + "=" + v
	}
	for _, item := range base {
		if k, v, ok := strings.Cut(item, "="); ok {
			put(k, v)
		}
	}
	for k, v := range overrides {
		put(k, v)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, byKey[k])
	}
	return out
}

func checkHealth(url string) (bool, error) {
	resp, err := healthClient.Get(url)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode >= 200 && resp.StatusCode < 300, nil
}

func (m *Manager) Ask(text string) AskResult {
	text = strings.TrimSpace(text)
	if text == "" {
		return AskResult{Error: "пустой вопрос"}
	}
	if len([]rune(text)) > 1000 {
		return AskResult{Error: "вопрос длиннее 1000 символов"}
	}
	bridgeExe := filepath.Join(m.root, "bridge", "bridge.exe")
	if _, err := os.Stat(bridgeExe); err != nil {
		return AskResult{Error: "не найден bridge/bridge.exe: " + err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bridgeExe, "-ask", text)
	cmd.Dir = filepath.Join(m.root, "bridge")
	hideWindow(cmd)
	out, err := cmd.CombinedOutput()
	raw := strings.TrimSpace(string(out))
	if len(raw) > 16000 {
		raw = raw[:16000] + "…"
	}
	res := AskResult{Raw: raw}
	if ctx.Err() == context.DeadlineExceeded {
		res.Error = "превышено время ожидания ответа (45 с)"
		return res
	}
	if raw != "" {
		lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
		marker := -1
		for i, line := range lines {
			if strings.HasPrefix(line, "источник: ") {
				marker = i
				res.Source = strings.TrimSpace(strings.TrimPrefix(line, "источник: "))
				break
			}
		}
		if marker >= 0 {
			res.Answer = strings.TrimSpace(strings.Join(lines[marker+1:], "\n"))
			res.OK = true
			return res
		}
	}
	if err != nil {
		res.Error = "мост завершился с ошибкой: " + err.Error()
	} else {
		res.Error = "не удалось разобрать ответ моста"
	}
	return res
}

func (m *Manager) assertKnown(name, action string) error {
	if name != "all" {
		if _, ok := m.services[name]; !ok {
			return fmt.Errorf("неизвестный сервис %q", name)
		}
	}
	switch action {
	case "start", "stop", "restart":
		return nil
	default:
		return fmt.Errorf("неизвестное действие %q", action)
	}
}
