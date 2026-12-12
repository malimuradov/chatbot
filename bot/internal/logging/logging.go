// Package logging writes JSON logs with PII masking.
//
// Only deployment-safe fields are logged. Free-form user text must be logged
// through this package so emails, phone numbers, cards, bearer tokens, and API
// keys are redacted before the line reaches disk.
package logging

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Level is a log severity.
type Level int

const (
	Debug Level = iota
	Info
	Warn
	Error
)

func ParseLevel(s string) (Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return Debug, nil
	case "info", "":
		return Info, nil
	case "warn", "warning":
		return Warn, nil
	case "error":
		return Error, nil
	}
	return Info, fmt.Errorf("unknown log level %q", s)
}

func (l Level) String() string {
	switch l {
	case Debug:
		return "debug"
	case Warn:
		return "warn"
	case Error:
		return "error"
	default:
		return "info"
	}
}

// Field is one structured log attribute.
type Field struct {
	Key   string
	Value any
}

func String(key, value string) Field        { return Field{Key: key, Value: value} }
func Int(key string, value int) Field       { return Field{Key: key, Value: value} }
func Int64(key string, value int64) Field   { return Field{Key: key, Value: value} }
func Float(key string, value float64) Field { return Field{Key: key, Value: value} }
func Bool(key string, value bool) Field     { return Field{Key: key, Value: value} }
func Err(err error) Field                   { return Field{Key: "error", Value: errString(err)} }
func Duration(key string, d time.Duration) Field {
	return Field{Key: key, Value: fmt.Sprintf("%.1fms", float64(d.Microseconds())/1000.0)}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Logger is a concurrency-safe JSON logger.
type Logger struct {
	mu     sync.Mutex
	out    io.Writer
	level  Level
	now    func() time.Time
	fields []Field
}

// New creates a logger. A nil out writes to stderr.
func New(out io.Writer, level Level, base ...Field) *Logger {
	if out == nil {
		out = os.Stderr
	}
	return &Logger{out: out, level: level, now: time.Now, fields: base}
}

// Discard returns a logger that drops everything.
func Discard() *Logger { return New(io.Discard, Error) }

// With returns a child logger with additional base fields.
func (l *Logger) With(fields ...Field) *Logger {
	if l == nil {
		return nil
	}
	merged := make([]Field, 0, len(l.fields)+len(fields))
	merged = append(merged, l.fields...)
	merged = append(merged, fields...)
	return &Logger{out: l.out, level: l.level, now: l.now, fields: merged}
}

func (l *Logger) Debug(msg string, fields ...Field) { l.log(Debug, msg, fields...) }
func (l *Logger) Info(msg string, fields ...Field)  { l.log(Info, msg, fields...) }
func (l *Logger) Warn(msg string, fields ...Field)  { l.log(Warn, msg, fields...) }
func (l *Logger) Error(msg string, fields ...Field) { l.log(Error, msg, fields...) }

func (l *Logger) log(level Level, msg string, fields ...Field) {
	if l == nil || level < l.level {
		return
	}
	record := make(map[string]any, 4+len(l.fields)+len(fields))
	record["ts"] = l.now().UTC().Format(time.RFC3339Nano)
	record["level"] = level.String()
	record["msg"] = Mask(msg)
	for _, f := range append(l.fields, fields...) {
		if f.Key == "" {
			continue
		}
		record[f.Key] = maskValue(f.Value)
	}
	line, err := json.Marshal(record)
	if err != nil {
		line = []byte(fmt.Sprintf(`{"level":"error","msg":"log marshal failed: %s"}`, err))
	}
	l.mu.Lock()
	_, _ = l.out.Write(append(line, '\n'))
	l.mu.Unlock()
}

func maskValue(v any) any {
	switch value := v.(type) {
	case string:
		return Mask(value)
	case error:
		return Mask(value.Error())
	case fmt.Stringer:
		return Mask(value.String())
	default:
		return v
	}
}

var (
	emailRe   = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	bearerRe  = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=\-]+`)
	apiKeyRe  = regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{6,}`)
	phoneRe   = regexp.MustCompile(`\+?\d[\d\s().\-]{7,}\d`)
	longNumRe = regexp.MustCompile(`\b\d{12,19}\b`)
)

// Mask redacts common PII and credentials in free-form text.
func Mask(s string) string {
	if s == "" {
		return s
	}
	s = emailRe.ReplaceAllString(s, "[email]")
	s = bearerRe.ReplaceAllString(s, "Bearer [redacted]")
	s = apiKeyRe.ReplaceAllString(s, "[redacted]")
	s = longNumRe.ReplaceAllString(s, "[number]")
	s = phoneRe.ReplaceAllString(s, "[phone]")
	return s
}

// HashID returns a short stable pseudonym for a user identifier. Logs use this
// instead of the raw channel user id.
func HashID(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:6])
}
