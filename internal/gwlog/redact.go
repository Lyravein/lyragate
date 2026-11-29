// Package gwlog owns structured logging, secret redaction and activity retention.
package gwlog

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
)

const masked = "[REDACTED]"

var bearer = regexp.MustCompile(`(?i)\bbearer\s+[^\s,;"']+`)
var assignment = regexp.MustCompile(`(?i)(access_token|refresh_token|api[_-]?key|password|store[_-]?key|client_secret|validation_url)["']?\s*[:=]\s*["']?[^\s,;"'}]+`)

type Redactor struct {
	mu      sync.RWMutex
	secrets []string
}

func NewRedactor(secrets ...string) *Redactor {
	r := &Redactor{}
	r.Register(secrets...)
	return r
}

// Register must run before a newly acquired secret can reach diagnostics.
func (r *Redactor) Register(secrets ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, value := range secrets {
		if value != "" {
			r.secrets = append(r.secrets, value)
		}
	}
	sort.Slice(r.secrets, func(i, j int) bool { return len(r.secrets[i]) > len(r.secrets[j]) })
}

func (r *Redactor) text(value string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, secret := range r.secrets {
		value = strings.ReplaceAll(value, secret, masked)
	}
	value = bearer.ReplaceAllString(value, "Bearer "+masked)
	return assignment.ReplaceAllString(value, masked)
}

func sensitive(key string) bool {
	normalized := strings.Map(func(c rune) rune {
		if unicode.IsLetter(c) || unicode.IsDigit(c) {
			return unicode.ToLower(c)
		}
		return -1
	}, key)
	for _, term := range []string{"token", "password", "secret", "apikey", "storekey", "authorization", "credential", "validationurl", "statemsg"} {
		if strings.Contains(normalized, term) {
			return true
		}
	}
	return normalized == "key" || normalized == "cookie" || normalized == "setcookie"
}

func (r *Redactor) attr(a slog.Attr) slog.Attr {
	key := r.text(a.Key)
	if sensitive(a.Key) {
		return slog.String(key, masked)
	}
	value := a.Value.Resolve()
	switch value.Kind() {
	case slog.KindString:
		return slog.String(key, r.text(value.String()))
	case slog.KindGroup:
		attrs := value.Group()
		clean := make([]slog.Attr, len(attrs))
		for i, attr := range attrs {
			clean[i] = r.attr(attr)
		}
		return slog.Attr{Key: key, Value: slog.GroupValue(clean...)}
	case slog.KindAny:
		return slog.Any(key, r.any(value.Any(), 0))
	default:
		a.Key = key
		a.Value = value
		return a
	}
}

func (r *Redactor) any(value any, depth int) any {
	if depth > 8 {
		return masked
	}
	if value == nil {
		return nil
	}
	if _, ok := value.(error); ok {
		return masked
	}
	if v, ok := value.(slog.LogValuer); ok {
		return r.attr(slog.Any("value", v)).Value.Any()
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.String:
		return r.text(v.String())
	case reflect.Bool:
		return v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return v.Uint()
	case reflect.Float32, reflect.Float64:
		return v.Float()
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return masked
		}
		out := make(map[string]any, v.Len())
		iter := v.MapRange()
		for iter.Next() {
			key := iter.Key().String()
			if sensitive(key) {
				out[r.text(key)] = masked
			} else {
				out[r.text(key)] = r.any(iter.Value().Interface(), depth+1)
			}
		}
		return out
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return masked
		}
		out := make([]any, v.Len())
		for i := range out {
			out[i] = r.any(v.Index(i).Interface(), depth+1)
		}
		return out
	default:
		// Opaque structs and pointers can have unsafe MarshalJSON/String methods.
		return masked
	}
}

type binding struct {
	group string
	attrs []slog.Attr
}

type handler struct {
	next     slog.Handler
	redactor *Redactor
	bindings []binding
}

func (h handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}
func (h handler) Handle(ctx context.Context, record slog.Record) error {
	clean := slog.NewRecord(record.Time, record.Level, h.redactor.text(record.Message), record.PC)
	record.Attrs(func(a slog.Attr) bool { clean.AddAttrs(h.redactor.attr(a)); return true })
	next := h.next
	for _, bound := range h.bindings {
		if bound.group != "" {
			next = next.WithGroup(h.redactor.text(bound.group))
		} else {
			attrs := make([]slog.Attr, len(bound.attrs))
			for i, a := range bound.attrs {
				attrs[i] = h.redactor.attr(a)
			}
			next = next.WithAttrs(attrs)
		}
	}
	return next.Handle(ctx, clean)
}
func (h handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.bindings = append(append([]binding(nil), h.bindings...), binding{attrs: append([]slog.Attr(nil), attrs...)})
	return h
}
func (h handler) WithGroup(name string) slog.Handler {
	if name != "" {
		h.bindings = append(append([]binding(nil), h.bindings...), binding{group: name})
	}
	return h
}

func (*Redactor) String() string   { return masked }
func (*Redactor) GoString() string { return masked }

var _ fmt.Stringer = (*Redactor)(nil)
