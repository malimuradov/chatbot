package session_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"chatbot.local/bot/internal/session"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func TestMemoryStoreRoundTripAndIsolation(t *testing.T) {
	store := session.NewMemory(time.Hour, 10)
	ctx := context.Background()
	state := session.State{
		UserID:  "u1",
		FlowID:  "flow",
		NodeID:  "step",
		Stack:   []string{"a"},
		History: []session.Turn{{Role: "user", Content: "hi"}},
	}
	if err := store.Put(ctx, state); err != nil {
		t.Fatal(err)
	}
	got, ok, err := store.Get(ctx, "u1")
	if err != nil || !ok {
		t.Fatalf("get = %v %v", ok, err)
	}
	if got.FlowID != "flow" || got.NodeID != "step" || len(got.History) != 1 {
		t.Fatalf("state = %+v", got)
	}
	if _, ok, _ := store.Get(ctx, "u2"); ok {
		t.Fatal("leaked state between users")
	}
	// Mutating the returned copy must not affect the store.
	got.History[0].Content = "changed"
	again, _, _ := store.Get(ctx, "u1")
	if again.History[0].Content != "hi" {
		t.Fatal("store returned aliased history")
	}
	if err := store.Delete(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := store.Get(ctx, "u1"); ok {
		t.Fatal("delete did not remove state")
	}
}

func TestMemoryStoreTTL(t *testing.T) {
	store := session.NewMemory(10*time.Minute, 10)
	clk := &clock{t: time.Unix(1000, 0)}
	store.SetClock(clk.now)
	ctx := context.Background()
	if err := store.Put(ctx, session.State{UserID: "u"}); err != nil {
		t.Fatal(err)
	}
	clk.advance(9 * time.Minute)
	if _, ok, _ := store.Get(ctx, "u"); !ok {
		t.Fatal("expired too early")
	}
	clk.advance(2 * time.Minute)
	if _, ok, _ := store.Get(ctx, "u"); ok {
		t.Fatal("state survived TTL")
	}
}

func TestMemoryStoreEvictsOldest(t *testing.T) {
	store := session.NewMemory(time.Hour, 2)
	clk := &clock{t: time.Unix(1000, 0)}
	store.SetClock(clk.now)
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		if err := store.Put(ctx, session.State{UserID: id}); err != nil {
			t.Fatal(err)
		}
		clk.advance(time.Second)
	}
	if err := store.Put(ctx, session.State{UserID: "c"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := store.Get(ctx, "a"); ok {
		t.Fatal("oldest entry was not evicted")
	}
	if _, ok, _ := store.Get(ctx, "c"); !ok {
		t.Fatal("newest entry missing")
	}
}

func TestMemoryStoreRejectsEmptyID(t *testing.T) {
	if err := session.NewMemory(time.Hour, 1).Put(context.Background(), session.State{}); err == nil {
		t.Fatal("expected error for empty user id")
	}
}

func TestRedisStoreProtocol(t *testing.T) {
	srv := newFakeRedis(t)
	defer srv.Close()
	store := session.NewRedis(srv.Addr(), "", "test:", 0, 90*time.Second, time.Second, time.Second)
	ctx := context.Background()

	if _, ok, err := store.Get(ctx, "missing"); err != nil || ok {
		t.Fatalf("missing = ok:%v err:%v", ok, err)
	}
	state := session.State{
		UserID:  "u1",
		FlowID:  "f",
		NodeID:  "n",
		History: []session.Turn{{Role: "user", Content: "hello"}},
	}
	if err := store.Put(ctx, state); err != nil {
		t.Fatal(err)
	}
	if got := srv.LastSetTTL(); got != 90 {
		t.Fatalf("TTL = %d, want 90", got)
	}
	got, ok, err := store.Get(ctx, "u1")
	if err != nil || !ok {
		t.Fatalf("get = %v %v", ok, err)
	}
	if got.FlowID != "f" || got.NodeID != "n" || len(got.History) != 1 {
		t.Fatalf("state = %+v", got)
	}
	if err := store.Delete(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := store.Get(ctx, "u1"); ok {
		t.Fatal("delete did not remove key")
	}
}

func TestRedisStoreDialFailure(t *testing.T) {
	store := session.NewRedis("127.0.0.1:1", "", "", 0, time.Minute, 200*time.Millisecond, 200*time.Millisecond)
	if _, _, err := store.Get(context.Background(), "u"); err == nil {
		t.Fatal("expected dial error")
	}
}

// fakeRedis is a minimal RESP server: GET, SET ... EX, DEL, AUTH, SELECT.
type fakeRedis struct {
	ln      net.Listener
	mu      sync.Mutex
	data    map[string]string
	lastTTL int
	wg      sync.WaitGroup
}

func newFakeRedis(t *testing.T) *fakeRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &fakeRedis{ln: ln, data: map[string]string{}}
	s.wg.Add(1)
	go s.accept()
	return s
}

func (s *fakeRedis) Addr() string { return s.ln.Addr().String() }

func (s *fakeRedis) LastSetTTL() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastTTL
}

func (s *fakeRedis) Close() {
	_ = s.ln.Close()
	s.wg.Wait()
}

func (s *fakeRedis) accept() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serve(conn)
		}()
	}
}

func (s *fakeRedis) serve(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	for {
		args, err := readCommand(r)
		if err != nil {
			return
		}
		s.handle(conn, args)
	}
}

func (s *fakeRedis) handle(w io.Writer, args []string) {
	if len(args) == 0 {
		fmt.Fprint(w, "-ERR empty\r\n")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch strings.ToUpper(args[0]) {
	case "AUTH", "SELECT":
		fmt.Fprint(w, "+OK\r\n")
	case "GET":
		if v, ok := s.data[args[1]]; ok {
			fmt.Fprintf(w, "$%d\r\n%s\r\n", len(v), v)
		} else {
			fmt.Fprint(w, "$-1\r\n")
		}
	case "SET":
		s.data[args[1]] = args[2]
		s.lastTTL = 0
		for i := 3; i+1 < len(args); i++ {
			if strings.EqualFold(args[i], "EX") {
				s.lastTTL, _ = strconv.Atoi(args[i+1])
			}
		}
		fmt.Fprint(w, "+OK\r\n")
	case "DEL":
		_, ok := s.data[args[1]]
		delete(s.data, args[1])
		if ok {
			fmt.Fprint(w, ":1\r\n")
		} else {
			fmt.Fprint(w, ":0\r\n")
		}
	default:
		fmt.Fprintf(w, "-ERR unknown %s\r\n", args[0])
	}
}

func readCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("bad array %q", line)
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 {
		return nil, fmt.Errorf("bad length %q", line)
	}
	args := make([]string, n)
	for i := 0; i < n; i++ {
		head, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		head = strings.TrimSuffix(strings.TrimSuffix(head, "\n"), "\r")
		if !strings.HasPrefix(head, "$") {
			return nil, fmt.Errorf("bad bulk %q", head)
		}
		l, err := strconv.Atoi(head[1:])
		if err != nil || l < 0 {
			return nil, fmt.Errorf("bad bulk length %q", head)
		}
		buf := make([]byte, l+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args[i] = string(buf[:l])
	}
	return args, nil
}
