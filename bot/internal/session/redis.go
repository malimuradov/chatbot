package session

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// Redis stores sessions as JSON values with a TTL. It speaks RESP directly;
// there is no third-party client. Each operation uses one short-lived
// connection, which keeps the implementation simple and safe for concurrent
// use.
type Redis struct {
	Addr        string
	Password    string
	DB          int
	Prefix      string
	TTL         time.Duration
	DialTimeout time.Duration
	IOTimeout   time.Duration
}

// NewRedis builds a Redis-backed store.
func NewRedis(addr, password, prefix string, db int, ttl time.Duration, dialTimeout, ioTimeout time.Duration) *Redis {
	if prefix == "" {
		prefix = "chatbot:session:"
	}
	if ttl <= 0 {
		ttl = time.Hour
	}
	if dialTimeout <= 0 {
		dialTimeout = 2 * time.Second
	}
	if ioTimeout <= 0 {
		ioTimeout = 2 * time.Second
	}
	return &Redis{
		Addr:        addr,
		Password:    password,
		DB:          db,
		Prefix:      prefix,
		TTL:         ttl,
		DialTimeout: dialTimeout,
		IOTimeout:   ioTimeout,
	}
}

func (r *Redis) Get(ctx context.Context, userID string) (State, bool, error) {
	if userID == "" {
		return State{}, false, nil
	}
	reply, err := r.do(ctx, "GET", r.key(userID))
	if err != nil {
		return State{}, false, err
	}
	if reply.nil {
		return State{}, false, nil
	}
	if reply.kind != bulk {
		return State{}, false, fmt.Errorf("session redis: GET returned kind %d", reply.kind)
	}
	var state State
	if err := json.Unmarshal(reply.bulk, &state); err != nil {
		return State{}, false, fmt.Errorf("session redis: decode state: %w", err)
	}
	if state.UserID == "" {
		state.UserID = userID
	}
	return state, true, nil
}

func (r *Redis) Put(ctx context.Context, state State) error {
	if state.UserID == "" {
		return fmt.Errorf("session: empty user id")
	}
	if state.UpdatedAt.IsZero() {
		state.UpdatedAt = time.Now().UTC()
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("session redis: encode state: %w", err)
	}
	seconds := int(r.TTL / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	reply, err := r.do(ctx, "SET", r.key(state.UserID), string(raw), "EX", strconv.Itoa(seconds))
	if err != nil {
		return err
	}
	if reply.kind == status && strings.EqualFold(string(reply.bulk), "OK") {
		return nil
	}
	return fmt.Errorf("session redis: unexpected SET reply")
}

func (r *Redis) Delete(ctx context.Context, userID string) error {
	_, err := r.do(ctx, "DEL", r.key(userID))
	return err
}

func (r *Redis) key(userID string) string { return r.Prefix + userID }

type replyKind int

const (
	status replyKind = iota
	bulk
	integer
	array
)

type reply struct {
	kind replyKind
	bulk []byte
	nil  bool
}

func (r *Redis) do(ctx context.Context, args ...string) (reply, error) {
	dialer := &net.Dialer{Timeout: r.DialTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", r.Addr)
	if err != nil {
		return reply{}, fmt.Errorf("session redis: dial: %w", err)
	}
	defer conn.Close()
	deadline := time.Now().Add(r.IOTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)

	reader := bufio.NewReader(conn)
	if r.Password != "" {
		if _, err := r.command(conn, reader, "AUTH", r.Password); err != nil {
			return reply{}, err
		}
	}
	if r.DB != 0 {
		if _, err := r.command(conn, reader, "SELECT", strconv.Itoa(r.DB)); err != nil {
			return reply{}, err
		}
	}
	return r.command(conn, reader, args...)
}

func (r *Redis) command(conn io.Writer, reader *bufio.Reader, args ...string) (reply, error) {
	var b strings.Builder
	b.WriteString("*")
	b.WriteString(strconv.Itoa(len(args)))
	b.WriteString("\r\n")
	for _, arg := range args {
		b.WriteString("$")
		b.WriteString(strconv.Itoa(len(arg)))
		b.WriteString("\r\n")
		b.WriteString(arg)
		b.WriteString("\r\n")
	}
	if _, err := io.WriteString(conn, b.String()); err != nil {
		return reply{}, fmt.Errorf("session redis: write: %w", err)
	}
	return readReply(reader)
}

func readReply(r *bufio.Reader) (reply, error) {
	prefix, err := r.ReadByte()
	if err != nil {
		return reply{}, fmt.Errorf("session redis: read: %w", err)
	}
	line, err := r.ReadString('\n')
	if err != nil {
		return reply{}, fmt.Errorf("session redis: read line: %w", err)
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	switch prefix {
	case '+':
		return reply{kind: status, bulk: []byte(line)}, nil
	case '-':
		return reply{}, fmt.Errorf("session redis: server error: %s", line)
	case ':':
		n, err := strconv.ParseInt(line, 10, 64)
		if err != nil {
			return reply{}, fmt.Errorf("session redis: bad integer: %w", err)
		}
		return reply{kind: integer, bulk: []byte(strconv.FormatInt(n, 10))}, nil
	case '$':
		n, err := strconv.Atoi(line)
		if err != nil {
			return reply{}, fmt.Errorf("session redis: bad bulk length: %w", err)
		}
		if n < 0 {
			return reply{kind: bulk, nil: true}, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return reply{}, fmt.Errorf("session redis: read bulk: %w", err)
		}
		return reply{kind: bulk, bulk: buf[:n]}, nil
	case '*':
		n, err := strconv.Atoi(line)
		if err != nil {
			return reply{}, fmt.Errorf("session redis: bad array length: %w", err)
		}
		for i := 0; i < n; i++ {
			if _, err := readReply(r); err != nil {
				return reply{}, err
			}
		}
		return reply{kind: array}, nil
	default:
		return reply{}, fmt.Errorf("session redis: unexpected reply prefix %q", prefix)
	}
}
