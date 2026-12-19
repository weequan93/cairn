package cairn

import (
	"context"
	"log/slog"
	"slices"
)

type field struct {
	groups []string
	attr   slog.Attr
}
type handler struct {
	client  *Client
	fields  []field
	groups  []string
	level   slog.Leveler
	onError func(error)
}

// Handler is a standard slog handler. slog discards Handle errors, so the
// optional hook reports queue and encoding errors to the application.
func (c *Client) Handler(minimum slog.Leveler, onError func(error)) slog.Handler {
	if minimum == nil {
		minimum = slog.LevelInfo
	}
	return &handler{client: c, level: minimum, onError: onError}
}
func (h *handler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level.Level() }
func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := *h
	next.fields = slices.Clone(h.fields)
	for _, a := range attrs {
		next.fields = append(next.fields, field{h.groups, a})
	}
	return &next
}
func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	next := *h
	next.groups = append(slices.Clone(h.groups), name)
	return &next
}
func setAttr(target map[string]any, groups []string, a slog.Attr) {
	value := a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if value.Kind() == slog.KindGroup {
		if a.Key != "" {
			groups = append(slices.Clone(groups), a.Key)
		}
		for _, child := range value.Group() {
			setAttr(target, groups, child)
		}
		return
	}
	for _, name := range groups {
		nested, _ := target[name].(map[string]any)
		if nested == nil {
			nested = map[string]any{}
			target[name] = nested
		}
		target = nested
	}
	v := value.Any()
	if err, ok := v.(error); ok {
		v = err.Error()
	}
	target[a.Key] = v
}
func (h *handler) Handle(_ context.Context, record slog.Record) error {
	event := Event{Message: record.Message, Timestamp: record.Time, Attributes: map[string]any{}}
	switch {
	case record.Level >= slog.LevelError:
		event.Level = "ERROR"
	case record.Level >= slog.LevelWarn:
		event.Level = "WARN"
	case record.Level >= slog.LevelInfo:
		event.Level = "INFO"
	default:
		event.Level = "DEBUG"
	}
	for _, f := range h.fields {
		setAttr(event.Attributes, f.groups, f.attr)
	}
	record.Attrs(func(a slog.Attr) bool { setAttr(event.Attributes, h.groups, a); return true })
	if trace, ok := event.Attributes["trace_id"].(string); ok {
		event.TraceID = trace
		delete(event.Attributes, "trace_id")
	}
	err := h.client.Log(event)
	if err != nil && h.onError != nil {
		h.onError(err)
	}
	return err
}
