package system

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// traefikEntry is the normalized log entry we stream to the frontend. It covers
// both of Traefik's line types (access logs and app/provider logs), which share
// stdout but have different fields.
type traefikEntry struct {
	Kind  string `json:"kind"` // "access" | "app"
	Time  string `json:"time,omitempty"`
	Level string `json:"level,omitempty"` // app logs
	Msg   string `json:"msg,omitempty"`   // app logs / raw fallback

	// access-log fields
	Method  string  `json:"method,omitempty"`
	Path    string  `json:"path,omitempty"`
	Status  int     `json:"status,omitempty"`
	Size    int64   `json:"size,omitempty"`        // response bytes
	DurMs   float64 `json:"duration_ms,omitempty"` // milliseconds
	Router  string  `json:"router,omitempty"`
	Service string  `json:"service,omitempty"`
	Client  string  `json:"client,omitempty"`
	Host    string  `json:"host,omitempty"`
}

// rawTraefikLine mirrors the fields Traefik actually emits (JSON access log +
// app log). We decode into this, then normalize into traefikEntry.
type rawTraefikLine struct {
	// common / app
	Time    string `json:"time"`
	Level   string `json:"level"`
	Msg     string `json:"msg"`
	Message string `json:"message"`
	// access log
	RequestMethod         string          `json:"RequestMethod"`
	RequestPath           string          `json:"RequestPath"`
	RequestHost           string          `json:"RequestHost"`
	DownstreamStatus      int             `json:"DownstreamStatus"`
	DownstreamContentSize int64           `json:"DownstreamContentSize"`
	Duration              json.RawMessage `json:"Duration"` // nanoseconds (number)
	RouterName            string          `json:"RouterName"`
	ServiceName           string          `json:"ServiceName"`
	ClientAddr            string          `json:"ClientAddr"`
	StartUTC              string          `json:"StartUTC"`
}

// normalize converts a decoded Traefik line into our unified entry.
func normalize(raw rawTraefikLine) traefikEntry {
	// Access-log lines carry a status/method; app lines carry msg.
	if raw.DownstreamStatus != 0 || raw.RequestMethod != "" {
		e := traefikEntry{
			Kind:    "access",
			Time:    raw.StartUTC,
			Method:  raw.RequestMethod,
			Path:    raw.RequestPath,
			Host:    raw.RequestHost,
			Status:  raw.DownstreamStatus,
			Size:    raw.DownstreamContentSize,
			Router:  raw.RouterName,
			Service: raw.ServiceName,
			Client:  raw.ClientAddr,
		}
		// Traefik logs Duration in nanoseconds -> convert to ms.
		if len(raw.Duration) > 0 {
			var ns float64
			if err := json.Unmarshal(raw.Duration, &ns); err == nil {
				e.DurMs = ns / 1e6
			}
		}
		return e
	}

	msg := raw.Message // JSON format uses "message"
	if msg == "" {
		msg = raw.Msg // fall back to "msg" (common/other formats)
	}
	return traefikEntry{
		Kind:  "app",
		Time:  raw.Time,
		Level: raw.Level,
		Msg:   msg,
	}
}

func (h *Handler) resolveProxyContainer(ctx context.Context) (string, error) {
	containers, err := h.runtime.ListContainers(ctx, true)
	if err != nil {
		return "", fmt.Errorf("list containers: %w", err)
	}
	var fallback string
	for _, c := range containers {
		if c.Labels["tidefly.role"] == "proxy" {
			return c.ID, nil
		}
		if c.Name == "tidefly_traefik" || c.Name == "tidefly_traefik_dev" {
			fallback = c.ID
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", fmt.Errorf("proxy container not found (no container labelled tidefly.role=proxy)")
}

func (h *Handler) TraefikLogs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	sendEvent := func(v any) {
		data, _ := json.Marshal(v)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
	}

	tail := 50
	if tailStr := r.URL.Query().Get("tail"); tailStr != "" {
		if n, err := strconv.Atoi(tailStr); err == nil && n > 0 {
			tail = n
		}
	}

	proxyID, err := h.resolveProxyContainer(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(w, "event: error\ndata: {\"error\":%q}\n\n", err.Error())
		flusher.Flush()
		return
	}

	logCh, err := h.streamContainerLogs(ctx, proxyID, tail)
	if err != nil {
		_, _ = fmt.Fprintf(w, "event: error\ndata: {\"error\":%q}\n\n", err.Error())
		flusher.Flush()
		return
	}

	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case line, ok := <-logCh:
			if !ok {
				return
			}
			var raw rawTraefikLine
			if err := json.Unmarshal([]byte(line), &raw); err != nil {
				// Not JSON at all -> pass through as a raw app line.
				sendEvent(traefikEntry{Kind: "app", Level: "info", Msg: line})
				continue
			}
			sendEvent(normalize(raw))
		case <-ticker.C:
			_, _ = fmt.Fprintf(w, "event: ping\ndata: {}\n\n")
			flusher.Flush()
		}
	}
}
