// Package logging provides the daemon's structured logger. Every component
// logs through a Logger that carries a stable component field, so a journal
// entry can be traced back to the WebSocket, DNS repair, job engine or
// heartbeat loop without parsing message prefixes.
package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
)

type Logger struct {
	component string
}

var (
	levelVar      slog.LevelVar
	defaultLogger atomic.Pointer[slog.Logger]
)

func init() {
	levelVar.Set(slog.LevelInfo)
	defaultLogger.Store(slog.New(newHandler(os.Stderr, "text")))
}

func newHandler(w io.Writer, format string) slog.Handler {
	opts := &slog.HandlerOptions{
		Level:       &levelVar,
		ReplaceAttr: redactAttr,
	}
	if strings.EqualFold(format, "json") {
		return slog.NewJSONHandler(w, opts)
	}
	return slog.NewTextHandler(w, opts)
}

// Init configures the global level and output format. It returns an error for
// an unknown level or format so a bad config fails at startup instead of
// silently falling back.
func Init(level, format string) error {
	lvl, err := ParseLevel(level)
	if err != nil {
		return err
	}
	format, err = normalizeFormat(format)
	if err != nil {
		return err
	}
	levelVar.Set(lvl)
	defaultLogger.Store(slog.New(newHandler(os.Stderr, format)))
	return nil
}

func initWithWriter(level, format string, w io.Writer) error {
	lvl, err := ParseLevel(level)
	if err != nil {
		return err
	}
	format, err = normalizeFormat(format)
	if err != nil {
		return err
	}
	levelVar.Set(lvl)
	defaultLogger.Store(slog.New(newHandler(w, format)))
	return nil
}

func normalizeFormat(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "text":
		return "text", nil
	case "json":
		return "json", nil
	default:
		return "", fmt.Errorf("unknown log format %q", value)
	}
}

func ParseLevel(value string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("unknown log level %q", value)
	}
}

// For returns a logger tagged with the component name.
func For(component string) *Logger {
	return &Logger{component: component}
}

func (l *Logger) log(level slog.Level, msg string, args ...any) {
	if l == nil {
		return
	}
	attrs := make([]any, 0, len(args)+2)
	attrs = append(attrs, "component", l.component)
	attrs = append(attrs, args...)
	defaultLogger.Load().Log(context.Background(), level, msg, attrs...)
}

func (l *Logger) Debug(msg string, args ...any) { l.log(slog.LevelDebug, msg, args...) }
func (l *Logger) Info(msg string, args ...any)  { l.log(slog.LevelInfo, msg, args...) }
func (l *Logger) Warn(msg string, args ...any)  { l.log(slog.LevelWarn, msg, args...) }
func (l *Logger) Error(msg string, args ...any) { l.log(slog.LevelError, msg, args...) }

func (l *Logger) Debugf(format string, args ...any) { l.Debug(fmt.Sprintf(format, args...)) }
func (l *Logger) Infof(format string, args ...any)  { l.Info(fmt.Sprintf(format, args...)) }
func (l *Logger) Warnf(format string, args ...any)  { l.Warn(fmt.Sprintf(format, args...)) }
func (l *Logger) Errorf(format string, args ...any) { l.Error(fmt.Sprintf(format, args...)) }

// Printf, Println and Print keep the existing call sites working while routing
// them through the structured logger.
func (l *Logger) Printf(format string, args ...any) { l.Infof(format, args...) }
func (l *Logger) Println(args ...any)               { l.Info(fmt.Sprint(args...)) }
func (l *Logger) Print(args ...any)                 { l.Info(fmt.Sprint(args...)) }

// redactAttr masks common secret keys as a final backstop. Callers should
// still avoid passing secrets at all.
func redactAttr(_ []string, a slog.Attr) slog.Attr {
	key := strings.ToLower(a.Key)
	for _, sensitive := range []string{"token", "password", "secret", "authorization", "cookie", "api_key"} {
		if strings.Contains(key, sensitive) {
			return slog.String(a.Key, "[REDACTED]")
		}
	}
	return a
}
