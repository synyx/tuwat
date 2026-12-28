package web

import (
	"bufio"
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	html "html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"runtime"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"
	"golang.org/x/net/websocket"

	"github.com/synyx/tuwat/pkg/aggregation"
	"github.com/synyx/tuwat/pkg/config"
	"github.com/synyx/tuwat/pkg/version"
	"github.com/synyx/tuwat/pkg/web/common"
)

//go:embed templates/*
var templates embed.FS

type WebHandler struct {
	routes []common.Route
	fs     fs.FS

	aggregator  *aggregation.Aggregator
	environment string
	style       string
	dashboards  map[string]*config.Dashboard

	templateCache map[string]*html.Template
	cacheMutex    sync.RWMutex
}

type webContent struct {
	Version     string
	Environment string
	Content     any
	Dashboards  map[string]*config.Dashboard
	Dashboard   string
	Style       string
}

var (
	TemplateError   = errors.New("template execution failed")
	DisconnectError = errors.New("client disconnected")
)

func NewWebHandler(cfg *config.Config, aggregator *aggregation.Aggregator) *WebHandler {
	handler := &WebHandler{
		aggregator:  aggregator,
		environment: cfg.Environment,
		style:       cfg.Style,
		dashboards:  cfg.Dashboards,
	}

	if dir, ok := os.LookupEnv("TUWAT_TEMPLATEDIR"); ok {
		if dir == "" {
			_, filename, _, _ := runtime.Caller(0)
			dir = path.Join(path.Dir(filename), "/templates")
		}
		handler.fs = os.DirFS(dir)
	} else {
		handler.fs, _ = fs.Sub(templates, "templates")
		handler.templateCache = make(map[string]*html.Template)
	}

	handler.routes = []common.Route{
		common.NewRoute("GET", "/", handler.alerts),
		common.NewRoute("GET", "/foo.php", http.RedirectHandler("/alerts/foo.php", http.StatusSeeOther).ServeHTTP),
		common.NewRoute("GET", "/alerts/([^/]+)", handler.alerts),
		common.NewRoute("GET", "/ws/(?:alerts/([^/]+))?", websocket.Handler(handler.wsalerts).ServeHTTP),
		common.NewRoute("GET", "/sse/(?:alerts/([^/]+))?", handler.ssealerts),
		common.NewRoute("POST", "/alerts/([^/]+)/silence", handler.silence),
	}

	return handler
}

func (h *WebHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if err := recover(); err != nil {
			switch err := err.(type) {
			case error:
				if errors.Is(err, DisconnectError) {
					slog.DebugContext(r.Context(), "panic serving", slog.Any("error", err))
				} else {
					slog.InfoContext(r.Context(), "panic serving", slog.Any("error", err))
				}
			default:
				slog.ErrorContext(r.Context(), "panic serving", slog.Any("error", err))
			}

			http.Error(w, "500 Internal Server Error", http.StatusInternalServerError)
		}
	}()

	if ok := common.HandleRoute(h.routes, w, r); !ok {
		h.notFound(w, r)
	}
}

func (h *WebHandler) cachedTemplate(templateDefinition string, templateFiles ...string) (*html.Template, error) {
	// If caching is disabled, always parse templates
	if h.templateCache == nil {
		return h.parseTemplate(templateDefinition, templateFiles...)
	}

	key := templateDefinition + ":" + strings.Join(templateFiles, ",")

	// Try to read from cache
	h.cacheMutex.RLock()
	tmpl, exists := h.templateCache[key]
	h.cacheMutex.RUnlock()
	if exists {
		return tmpl, nil
	}

	// Cache miss
	h.cacheMutex.Lock()
	defer h.cacheMutex.Unlock()

	// Double-check, might race between dropping the read-lock and acquiring the write-lock
	if tmpl, exists := h.templateCache[key]; exists {
		return tmpl, nil
	}

	// Cache only if parsing succeeded
	tmpl, err := h.parseTemplate(templateDefinition, templateFiles...)
	if err != nil {
		return nil, err
	}

	h.templateCache[key] = tmpl
	return tmpl, nil
}

func (h *WebHandler) parseTemplate(templateDefinition string, templateFiles ...string) (*html.Template, error) {
	funcs := html.FuncMap{
		"niceDuration": niceDuration,
		"niceDateTime": niceDateTime,
		"json":         formatJson,
	}
	tmpl := html.New(templateDefinition).Funcs(funcs)
	return tmpl.ParseFS(h.fs, templateFiles...)
}

type renderFunc func(w http.ResponseWriter, statusCode int, data webContent)

func (h *WebHandler) baseRenderer(req *http.Request, dashboardName string, templateFiles ...string) renderFunc {
	templateDefinition := "base"

	tmpl, err := h.cachedTemplate(templateDefinition, templateFiles...)
	if err != nil {
		slog.ErrorContext(req.Context(), "compiling template failed", slog.Any("error", err))
		panic(err)
	}

	return func(w http.ResponseWriter, statusCode int, data webContent) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(statusCode)

		data.Version = version.Info.Version
		data.Environment = h.environment
		data.Style = h.style
		data.Dashboards = h.dashboards
		data.Dashboard = dashboardName

		if err := tmpl.ExecuteTemplate(w, templateDefinition, data); err != nil {
			panic(errors.Join(TemplateError, err))
		}
	}
}

func (h *WebHandler) partialRenderer(req *http.Request, dashboardName string, templateFiles ...string) renderFunc {
	templateDefinition := "base"

	tmpl, err := h.cachedTemplate(templateDefinition, templateFiles...)
	if err != nil {
		slog.ErrorContext(req.Context(), "compiling template failed", slog.Any("error", err))
		panic(err)
	}

	return func(w http.ResponseWriter, statusCode int, data webContent) {
		w.Header().Set("Content-Type", "text/vnd.turbo-stream.html")
		w.WriteHeader(statusCode)

		data.Version = version.Info.Version
		data.Environment = h.environment
		data.Style = h.style
		data.Dashboard = dashboardName

		if err := tmpl.ExecuteTemplate(w, templateDefinition, data); err != nil {
			panic(errors.Join(TemplateError, err))
		}
	}
}

type sseRenderFunc func(data webContent) error

func (h *WebHandler) sseRenderer(w http.ResponseWriter, req *http.Request, patterns ...string) (sseRenderFunc, context.CancelFunc) {
	templateFiles := append([]string{"_stream.gohtml"}, patterns...)
	templateDefinition := "content-container"

	tmpl, err := h.cachedTemplate(templateDefinition, templateFiles...)
	if err != nil {
		slog.ErrorContext(req.Context(), "compiling template failed", slog.Any("error", err))
		return func(data webContent) error {
			return err
		}, func() {}
	}

	// prepare the flusher
	flusher, ok := w.(http.Flusher)
	if !ok {
		panic("sse: response writer does not implement flush interface")
	}
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Minute)
	req = req.WithContext(ctx)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

	if _, err := fmt.Fprint(w, "retry: 60000\n\n"); err != nil {
		return func(data webContent) error {
			return err
		}, cancel
	}

	flusher.Flush()

	return func(data webContent) error {
		data.Version = version.Info.Version
		data.Environment = h.environment
		data.Style = h.style

		buf := new(bytes.Buffer)

		if err := tmpl.ExecuteTemplate(buf, templateDefinition, data); err != nil {
			panic(errors.Join(TemplateError, err))
		}

		tr := trace.SpanFromContext(req.Context())
		if _, err := fmt.Fprintf(w, "id: %s\n", tr.SpanContext().TraceID()); err != nil {
			panic(errors.Join(DisconnectError, err))
		}
		if _, err := fmt.Fprint(w, "event: message\n"); err != nil {
			panic(errors.Join(DisconnectError, err))
		}

		scanner := bufio.NewScanner(buf)
		for scanner.Scan() {
			if _, err := w.Write([]byte("data: ")); err != nil {
				panic(errors.Join(DisconnectError, err))
			}
			if _, err := w.Write(scanner.Bytes()); err != nil {
				panic(errors.Join(DisconnectError, err))
			}
			if _, err := w.Write([]byte("\n")); err != nil {
				panic(errors.Join(DisconnectError, err))
			}
		}

		if _, err := w.Write([]byte("\n")); err != nil {
			panic(errors.Join(DisconnectError, err))
		}
		flusher.Flush()

		return nil
	}, cancel
}

type wsRenderFunc func(data webContent)

func (h *WebHandler) wsRenderer(s *websocket.Conn, patterns ...string) wsRenderFunc {
	templateFiles := append([]string{"_stream.gohtml"}, patterns...)
	templateDefinition := "content-container"

	tmpl, err := h.cachedTemplate(templateDefinition, templateFiles...)
	if err != nil {
		panic(errors.Join(TemplateError, err))
	}

	return func(data webContent) {
		w, err := s.NewFrameWriter(websocket.TextFrame)
		if err != nil {
			panic(fmt.Errorf("cannot create websocket text frame writer: %w", err))
		}

		data.Version = version.Info.Version
		data.Environment = h.environment
		data.Style = h.style

		// Note: we need to buffer the fully rendered template, it needs to be sent
		// in one go to the frontend, otherwise Hotwire will not be able to piece
		// it together.
		buf := new(bytes.Buffer)

		if err := tmpl.ExecuteTemplate(buf, templateDefinition, data); err != nil {
			panic(errors.Join(TemplateError, err))
		}

		if _, err = w.Write(buf.Bytes()); err != nil {
			panic(errors.Join(DisconnectError, err))
		}
	}
}

func niceDuration(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	d := time.Now().Sub(t)
	if d > 2*time.Hour*24 {
		return fmt.Sprintf("%.0fd", d.Hours()/24)
	} else if d > 2*time.Hour {
		return fmt.Sprintf("%.0fh", d.Hours())
	} else if d > 2*time.Minute {
		return fmt.Sprintf("%.0fm", d.Minutes())
	} else if d > 0 {
		return fmt.Sprintf("%.0fs", d.Seconds())
	} else {
		return d.String()
	}
}

func niceDateTime(t time.Time) string {
	return t.Format(time.RFC3339)
}

func formatJson(s any) string {
	x, _ := json.MarshalIndent(s, "", "  ")
	return string(x)
}
