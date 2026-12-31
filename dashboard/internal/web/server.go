// Package web serves the embedded memoir-ui frontend, REST endpoints, and fsnotify SSE stream.
package web

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BaankeyBihari/memoir-skill/dashboard/internal/render"
	"github.com/BaankeyBihari/memoir-skill/dashboard/internal/store"
)

const (
	hdrCacheControl = "Cache-Control"
	hdrContentType  = "Content-Type"
	valNoCache      = "no-cache"
	assetFavicon    = "assets/favicon.svg"
	eventChange     = "change"
	appName         = "memoir-ui"
)

//go:embed assets/*
var assetsFS embed.FS

// Server serves the embedded dashboard UI, store tree/file/search/GC APIs, and SSE live-reload endpoints.
type Server struct {
	StoreRoot string
	Port      int
	Hub       *Hub
	Search    *store.SearchIndex
	Version   string // reported by /api/health so `memoir-ui status` can show it
	Warning   string // startup store warning shown as a banner (FR-5.7)
	Cache     *store.StoreCache
	// OnSelect starts watching and indexing a cached store chosen from the store menu (FR-5.7).
	OnSelect func(root string) (*store.SearchIndex, error)

	mu sync.RWMutex // guards StoreRoot, Search and Warning once serving
}

func (s *Server) current() (string, *store.SearchIndex) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.StoreRoot, s.Search
}

// NewServer constructs a dashboard HTTP server.
func NewServer(storeRoot string, port int, hub *Hub, search *store.SearchIndex) *Server {
	return &Server{
		StoreRoot: storeRoot,
		Port:      port,
		Hub:       hub,
		Search:    search,
	}
}

// Handler returns the HTTP handler wrapped with localhost origin protection.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handleIndex)
	mux.HandleFunc("GET /favicon.ico", s.handleFavicon)

	sub, err := fs.Sub(assetsFS, "assets")
	if err != nil {
		panic(err)
	}
	assetServer := http.StripPrefix("/assets/", http.FileServer(http.FS(sub)))
	mux.Handle("GET /assets/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(hdrCacheControl, valNoCache)
		assetServer.ServeHTTP(w, r)
	}))

	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/tree", s.handleTree)
	mux.HandleFunc("GET /api/file", s.handleFile)
	mux.HandleFunc("GET /api/search", s.handleSearch)
	mux.HandleFunc("GET /api/gc", s.handleGCList)
	mux.HandleFunc("POST /api/gc/prune", s.handleGCPrune)
	mux.HandleFunc("GET /api/stores", s.handleStores)
	mux.HandleFunc("POST /api/stores/select", s.handleSelectStore)
	mux.HandleFunc("GET /events", s.handleEvents)

	return s.localhostGuard(mux)
}

func (s *Server) localhostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			origin := strings.TrimSpace(r.Header.Get("Origin"))
			if origin != "" && !s.isAllowedOrigin(origin) {
				writeJSONError(w, http.StatusForbidden, "forbidden origin")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) isAllowedOrigin(origin string) bool {
	if s.Port > 0 {
		expected1 := fmt.Sprintf("http://127.0.0.1:%d", s.Port)
		expected2 := fmt.Sprintf("http://localhost:%d", s.Port)
		return origin == expected1 || origin == expected2
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return u.Scheme == "http" && (host == "127.0.0.1" || host == "localhost")
}

func (s *Server) faviconVersion() string {
	v := strings.TrimSpace(s.Version)
	if v != "" && v != "dev" {
		return url.QueryEscape(v)
	}
	if data, err := assetsFS.ReadFile(assetFavicon); err == nil {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:4])
	}
	return "1"
}

func (s *Server) readEmbeddedAsset(w http.ResponseWriter, assetPath, missingMsg string) ([]byte, bool) {
	data, err := assetsFS.ReadFile(assetPath)
	if err != nil {
		http.Error(w, missingMsg, http.StatusInternalServerError)
		return nil, false
	}
	return data, true
}

func writeEmbeddedResponse(w http.ResponseWriter, contentType string, data []byte) {
	w.Header().Set(hdrContentType, contentType)
	w.Header().Set(hdrCacheControl, valNoCache)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		http.NotFound(w, r)
		return
	}
	data, ok := s.readEmbeddedAsset(w, "assets/index.html", "missing embedded index")
	if !ok {
		return
	}
	rendered := strings.Replace(
		string(data),
		`href="/assets/favicon.svg"`,
		`href="/assets/favicon.svg?v=`+s.faviconVersion()+`"`,
		1,
	)
	writeEmbeddedResponse(w, "text/html; charset=utf-8", []byte(rendered))
}

func (s *Server) handleFavicon(w http.ResponseWriter, _ *http.Request) {
	data, ok := s.readEmbeddedAsset(w, assetFavicon, "missing embedded favicon")
	if !ok {
		return
	}
	writeEmbeddedResponse(w, "image/svg+xml", data)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	root, _ := s.current()
	info, err := os.Stat(root)
	exists := err == nil && info.IsDir()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":       "ok",
		"store":        root,
		"store_exists": exists,
		"port":         s.Port,
		"app":          appName,
		"pid":          os.Getpid(),
		"version":      s.Version,
	})
}

func (s *Server) handleTree(w http.ResponseWriter, _ *http.Request) {
	root, _ := s.current()
	tree, err := store.Scan(root)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, tree)
}

func (s *Server) handleFile(w http.ResponseWriter, r *http.Request) {
	relPath := strings.TrimSpace(r.URL.Query().Get("path"))
	root, _ := s.current()
	resolved, err := store.ResolveSafeFile(root, relPath)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrInvalidPath):
			writeJSONError(w, http.StatusBadRequest, "invalid file path")
		case errors.Is(err, store.ErrNotFound):
			writeJSONError(w, http.StatusNotFound, "file not found")
		default:
			writeJSONError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	raw, err := os.ReadFile(resolved)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSONError(w, http.StatusNotFound, "file not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	cleanRel := path.Clean(relPath)
	kind, archived := store.ClassifyFile(cleanRel)
	rawStr := string(raw)

	doc, err := render.RenderDocument(root, cleanRel, rawStr)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"path":           cleanRel,
		"name":           path.Base(cleanRel),
		"title":          doc.Title,
		"kind":           kind,
		"archived":       archived,
		"raw":            rawStr,
		"html":           doc.HTML,
		"badges":         doc.Badges,
		"sources":        doc.Sources,
		"backlinks":      doc.Backlinks,
		"decision_chain": doc.DecisionChain,
	})
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	docType := strings.TrimSpace(r.URL.Query().Get("type"))
	limit := 50
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		if parsed, err := strconv.Atoi(rawLimit); err == nil && parsed > 0 {
			limit = parsed
		}
	}

	root, idx := s.current()
	if idx == nil {
		idx = store.NewSearchIndex(root)
		_ = idx.Rebuild()
	}

	results := idx.Query(q, scope, docType, limit)
	writeJSON(w, http.StatusOK, map[string]any{
		"query":   q,
		"scope":   scope,
		"type":    docType,
		"total":   len(results),
		"results": results,
	})
}

func (s *Server) handleGCList(w http.ResponseWriter, _ *http.Request) {
	root, _ := s.current()
	orphans, err := store.ListOrphans(root)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"orphans": orphans,
	})
}

func (s *Server) cachedStores() []string {
	if s.Cache == nil {
		return make([]string, 0)
	}
	return s.Cache.List()
}

func (s *Server) handleStores(w http.ResponseWriter, _ *http.Request) {
	root, _ := s.current()
	s.mu.RLock()
	warning := s.Warning
	s.mu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"stores":  s.cachedStores(),
		"current": root,
		"warning": warning,
	})
}

// handleSelectStore switches to a cached store by index; it never accepts a path (FR-5.7).
func (s *Server) handleSelectStore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Index *int `json:"index"`
	}
	stores := s.cachedStores()
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Index == nil || *req.Index < 0 || *req.Index >= len(stores) {
		writeJSONError(w, http.StatusBadRequest, "index of a cached store is required")
		return
	}
	if s.OnSelect == nil {
		writeJSONError(w, http.StatusNotImplemented, "store switching is not available")
		return
	}
	root := stores[*req.Index]
	idx, err := s.OnSelect(root)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.mu.Lock()
	s.StoreRoot, s.Search, s.Warning = root, idx, ""
	s.mu.Unlock()
	if s.Hub != nil {
		s.Hub.Broadcast(Event{Type: "store", Path: root, Timestamp: time.Now().UTC().Format(time.RFC3339)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"current": root})
}

func (s *Server) handleGCPrune(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path    string `json:"path"`
		Confirm bool   `json:"confirm"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	req.Path = strings.TrimSpace(req.Path)
	if !req.Confirm || req.Path == "" {
		writeJSONError(w, http.StatusBadRequest, "path and confirm=true are required")
		return
	}

	root, idx := s.current()
	if err := store.PruneOrphan(root, req.Path); err != nil {
		switch {
		case errors.Is(err, store.ErrInvalidPath):
			writeJSONError(w, http.StatusBadRequest, "invalid orphan path")
		case errors.Is(err, store.ErrNotFound):
			writeJSONError(w, http.StatusNotFound, "orphan path not found")
		case errors.Is(err, store.ErrNotOrphaned):
			writeJSONError(w, http.StatusConflict, err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	if idx != nil {
		_ = idx.Rebuild()
	}
	if s.Hub != nil {
		s.Hub.Broadcast(Event{
			Type:      eventChange,
			Op:        "remove",
			Path:      req.Path,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status": "pruned",
		"path":   req.Path,
	})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	w.Header().Set(hdrContentType, "text/event-stream")
	w.Header().Set(hdrCacheControl, valNoCache)
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsub := s.Hub.Subscribe()
	defer unsub()

	connected := Event{
		Type:      "connected",
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
	if err := writeSSEEvent(w, "connected", connected); err != nil {
		return
	}
	flusher.Flush()

	keepalive := time.NewTicker(30 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.Hub.Done():
			return
		case ev := <-ch:
			eventName := ev.Type
			if eventName == "" {
				eventName = eventChange
			}
			if err := writeSSEEvent(w, eventName, ev); err != nil {
				return
			}
			flusher.Flush()
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func writeSSEEvent(w http.ResponseWriter, name string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data)
	return err
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set(hdrContentType, "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
