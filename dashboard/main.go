// Package main implements the memoir-ui local web dashboard and CLI.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/BaankeyBihari/memoir-skill/dashboard/internal/store"
	"github.com/BaankeyBihari/memoir-skill/dashboard/internal/web"
)

const appName = "memoir-ui"

var version = "dev"

// latestURL is the GitHub API endpoint check-update asks; tests point it at a local server.
var latestURL = "https://api.github.com/repos/BaankeyBihari/memoir-skill/releases/latest"

const installCmd = "curl -fsSL https://raw.githubusercontent.com/BaankeyBihari/memoir-skill/main/scripts/install.sh | bash"

const usage = `Usage: memoir-ui [command] [flags]

Commands:
  (none)        Run the dashboard server in the foreground (--port, --store, --open, --version)
  dashboard     Start the server in the background if needed and open it (--port, --store)
  status        Show whether memoir-ui is running (--port)
  shutdown      Stop the memoir-ui running on a port (--port)
  check-update  Compare installed versions with the latest GitHub release
  help          Show this help

--port defaults to 7337. Set $BROWSER to choose the browser.
`

func main() {
	args := os.Args[1:]
	cmd := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "":
		serve(args)
	case "dashboard":
		err = dashboard(args)
	case "status":
		err = status(args)
	case "shutdown":
		err = shutdown(args)
	case "check-update":
		err = checkUpdate(os.Stdout)
	case "help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "memoir-ui: unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, appName+":", err)
		os.Exit(1)
	}
}

func newFlags(name string) (*flag.FlagSet, *int) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	fs.Usage = func() { _, _ = fmt.Fprint(fs.Output(), usage) }
	return fs, fs.Int("port", 7337, "HTTP listen port")
}

func runHTTPServer(ctx context.Context, ln net.Listener, srv *web.Server, hub *web.Hub) error {
	httpServer := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		log.Printf("%s shutting down", appName)
		hub.Close()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		return nil
	}
}

func serve(args []string) {
	fs, port := newFlags(appName)
	storeFlag := fs.String("store", "", "Memoir store root (defaults to $MEMOIR_STORE or ~/.memoir)")
	openFlag := fs.Bool("open", false, "Open the dashboard in the default browser")
	versionFlag := fs.Bool("version", false, "Print version and exit")
	_ = fs.Parse(args)

	if *versionFlag {
		fmt.Println(version)
		return
	}
	if *port < 1 || *port > 65535 {
		log.Fatalf("invalid --port %d: must be between 1 and 65535", *port)
	}

	cache := storeCache()
	storeRoot, warning, err := resolveStore(*storeFlag, cache)
	if err != nil {
		log.Fatalf("resolve store root: %v", err)
	}
	if warning != "" {
		fmt.Fprintln(os.Stderr, "[memoir-ui] "+warning)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", *port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("listen %s: %v", addr, err)
	}

	hub := web.NewHub()
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	watch := storeWatch{ctx: ctx, hub: hub}
	searchIdx, err := watch.start(storeRoot)
	if err != nil {
		log.Fatalf("init watcher: %v", err)
	}

	srv := web.NewServer(storeRoot, *port, hub, searchIdx)
	srv.Version = version
	srv.Warning = warning
	srv.Cache = cache
	srv.OnSelect = func(root string) (*store.SearchIndex, error) {
		idx, err := watch.start(root)
		if err == nil {
			touchStore(cache, root)
		}
		return idx, err
	}

	url := fmt.Sprintf("http://%s", addr)
	log.Printf("%s listening on %s (store: %s)", appName, url, storeRoot)
	if *openFlag {
		go openBrowser(url)
	}

	serveErr := runHTTPServer(ctx, ln, srv, hub)
	stopSignals()
	if serveErr != nil {
		log.Fatalf("server error: %v", serveErr)
	}
}

// storeWatch owns the search index and file watcher for the current store, so a store switch
// stops the old watcher before starting the new one (FR-5.7).
type storeWatch struct {
	ctx    context.Context
	hub    *web.Hub
	mu     sync.Mutex
	cancel context.CancelFunc
}

func (sw *storeWatch) start(root string) (*store.SearchIndex, error) {
	idx := store.NewSearchIndex(root)
	if err := idx.Rebuild(); err != nil {
		log.Printf("%s: search index build: %v", appName, err)
	}
	watcher, err := web.NewWatcher(root, sw.hub, 100*time.Millisecond, func(web.Event) {
		if err := idx.Rebuild(); err != nil {
			log.Printf("%s: search reindex error: %v", appName, err)
		}
	})
	if err != nil {
		return nil, err
	}
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if sw.cancel != nil {
		sw.cancel()
	}
	ctx, cancel := context.WithCancel(sw.ctx)
	sw.cancel = cancel
	go watcher.Start(ctx)
	return idx, nil
}

// resolveStore picks the store per FR-5.7: --store, $MEMOIR_STORE, a cached launch directory, then ~/.memoir.
// An invalid explicit store falls back to the default with a warning and is never cached.
func resolveStore(explicit string, cache *store.StoreCache) (root, warning string, err error) {
	def, err := expandStorePath("~/.memoir")
	if err != nil {
		return "", "", err
	}
	candidate := strings.TrimSpace(explicit)
	if candidate == "" {
		candidate = strings.TrimSpace(os.Getenv("MEMOIR_STORE"))
	}
	if candidate != "" {
		path, err := expandStorePath(candidate)
		if err != nil {
			return "", "", err
		}
		if !store.ValidStore(path) {
			return def, fmt.Sprintf("%s is not a memoir store (no valid store.json); showing %s", path, def), nil
		}
		return touchStore(cache, path), "", nil
	}
	if cwd, err := os.Getwd(); err == nil {
		if real, err := filepath.EvalSymlinks(cwd); err == nil && slices.Contains(cache.List(), real) {
			return touchStore(cache, real), "", nil
		}
	}
	if store.ValidStore(def) {
		return touchStore(cache, def), "", nil
	}
	return def, "", nil
}

// touchStore records a valid store under its canonical path and returns that path.
// A cache write failure is logged and never blocks serving.
func touchStore(cache *store.StoreCache, path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	if err := cache.Touch(path); err != nil {
		log.Printf("%s: store cache: %v", appName, err)
	}
	return path
}

func storeCache() *store.StoreCache {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = os.TempDir()
	}
	return &store.StoreCache{Path: filepath.Join(dir, appName, "stores.json")}
}

func expandStorePath(raw string) (string, error) {
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if raw == "~" {
			raw = home
		} else {
			raw = filepath.Join(home, strings.TrimPrefix(raw, "~/"))
		}
	}

	return filepath.Abs(filepath.Clean(raw))
}

// health is the part of GET /api/health the lifecycle subcommands read.
type health struct {
	App     string `json:"app"`
	PID     int    `json:"pid"`
	Version string `json:"version"`
	Store   string `json:"store"`
}

// probe reports the memoir-ui on port, if one answers; any other listener does not count (FR-5.6).
func probe(port int) (health, bool) {
	client := http.Client{Timeout: time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/health", port))
	if err != nil {
		return health{}, false
	}
	defer func() { _ = resp.Body.Close() }()
	var h health
	if json.NewDecoder(resp.Body).Decode(&h) != nil || h.App != appName || h.PID <= 0 {
		return health{}, false
	}
	return h, true
}

// waitFor polls probe until it reports want or 5 s pass.
func waitFor(port int, want bool) (health, bool) {
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		h, ok := probe(port)
		if ok == want || time.Now().After(deadline) {
			return h, ok
		}
	}
}

func startBackgroundServer(port int, addr, storePath string) (health, string, error) {
	if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = conn.Close()
		return health{}, "", fmt.Errorf("port %d is in use by another program (maybe an older memoir-ui); stop it or pass --port <other>", port)
	}
	exe, err := os.Executable()
	if err != nil {
		return health{}, "", err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return health{}, "", err
	}
	logPath := filepath.Join(cache, appName, "memoir-ui.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o750); err != nil {
		return health{}, "", err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return health{}, "", err
	}
	defer func() { _ = logFile.Close() }()

	serveArgs := []string{"--port", strconv.Itoa(port)}
	if storePath != "" {
		serveArgs = append(serveArgs, "--store", storePath)
	}
	cmd := exec.Command(exe, serveArgs...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // outlive this terminal
	if err := cmd.Start(); err != nil {
		return health{}, "", err
	}
	_ = cmd.Process.Release()

	h, ok := waitFor(port, true)
	if !ok {
		return health{}, "", fmt.Errorf("memoir-ui did not start on port %d within 5s; see %s", port, logPath)
	}
	return h, logPath, nil
}

func dashboard(args []string) error {
	fs, port := newFlags("dashboard")
	storeFlag := fs.String("store", "", "Memoir store root (defaults to $MEMOIR_STORE or ~/.memoir)")
	_ = fs.Parse(args)
	addr := fmt.Sprintf("127.0.0.1:%d", *port)
	url := "http://" + addr

	if h, ok := probe(*port); ok {
		fmt.Printf("already running %s pid=%d\n", url, h.PID)
		if err := announceStore(*storeFlag, h.Store, storeCache()); err != nil {
			return err
		}
		openBrowser(url)
		return nil
	}
	h, logPath, err := startBackgroundServer(*port, addr, *storeFlag)
	if err != nil {
		return err
	}
	fmt.Printf("started %s pid=%d log=%s\n", url, h.PID, logPath)
	openBrowser(url)
	return nil
}

// announceStore lets a running instance offer a newly requested store through the shared cache,
// since the server never takes a path over HTTP (FR-5.7).
func announceStore(requested, current string, cache *store.StoreCache) error {
	if strings.TrimSpace(requested) == "" {
		return nil
	}
	path, err := expandStorePath(strings.TrimSpace(requested))
	if err != nil {
		return err
	}
	if !store.ValidStore(path) {
		fmt.Fprintf(os.Stderr, "[memoir-ui] %s is not a memoir store (no valid store.json); not added\n", path)
		return nil
	}
	if path = touchStore(cache, path); path != current {
		fmt.Printf("memoir-ui already runs with %s; choose %s from the store menu\n", current, path)
	}
	return nil
}

func status(args []string) error {
	fs, port := newFlags("status")
	_ = fs.Parse(args)
	h, ok := probe(*port)
	if !ok {
		return fmt.Errorf("not running on %d", *port)
	}
	fmt.Printf("running http://127.0.0.1:%d pid=%d version=%s store=%s\n", *port, h.PID, h.Version, h.Store)
	return nil
}

func shutdown(args []string) error {
	fs, port := newFlags("shutdown")
	_ = fs.Parse(args)
	h, ok := probe(*port)
	if !ok {
		fmt.Println("not running")
		return nil
	}
	// A signal, not an HTTP endpoint: any browser page can reach localhost (FR-5.6).
	if err := syscall.Kill(h.PID, syscall.SIGTERM); err != nil {
		return fmt.Errorf("stop pid %d: %w", h.PID, err)
	}
	if _, ok := waitFor(*port, false); ok {
		return fmt.Errorf("pid %d did not stop within 5s", h.PID)
	}
	fmt.Printf("stopped %d\n", h.PID)
	return nil
}

var calver = regexp.MustCompile(`^([0-9]{4})\.([0-9]{1,2})\.([0-9]+)$`)

// compareCalVer orders two YYYY.M.N versions numerically; ok is false when either is not one (e.g. "dev").
func compareCalVer(a, b string) (cmp int, ok bool) {
	pa, pb := calver.FindStringSubmatch(a), calver.FindStringSubmatch(b)
	if pa == nil || pb == nil {
		return 0, false
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			if x < y {
				return -1, true
			}
			return 1, true
		}
	}
	return 0, true
}

// checkUpdate makes the one network call memoir-ui ever makes, and only on request (NFR-2.1).
func checkUpdate(out io.Writer) error {
	client := http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequest(http.MethodGet, latestURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("check latest release: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var rel struct {
		Tag string `json:"tag_name"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&rel) != nil || calver.FindString(rel.Tag) == "" {
		return fmt.Errorf("check latest release: unexpected response (HTTP %d)", resp.StatusCode)
	}

	installed := [][2]string{{appName, version}}
	home, _ := os.UserHomeDir()
	for _, skill := range []string{"memoir", "memoir-wiki"} {
		data, _ := os.ReadFile(filepath.Join(home, ".agents", "skills", skill, "VERSION"))
		installed = append(installed, [2]string{skill, strings.TrimSpace(string(data))})
	}
	_, _ = fmt.Fprintf(out, "latest       %s\n", rel.Tag)
	stale := false
	for _, c := range installed {
		state := "current"
		switch cmp, ok := compareCalVer(c[1], rel.Tag); {
		case !ok:
			state, c[1] = "unknown", displayVersion(c[1])
		case cmp < 0:
			state = "behind"
		}
		stale = stale || state != "current"
		_, _ = fmt.Fprintf(out, "%-12s %s (%s)\n", c[0], c[1], state)
	}
	if stale {
		_, _ = fmt.Fprintf(out, "\nUpdate with:\n  %s\n", installCmd)
	}
	return nil
}

// displayVersion names a version that is not YYYY.M.N for display.
func displayVersion(v string) string {
	if v == "" {
		return "not found"
	}
	return v
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "linux":
		cmd = exec.Command("xdg-open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		return
	}
	if browser := os.Getenv("BROWSER"); browser != "" {
		cmd = exec.Command(browser, url)
	}
	if err := cmd.Start(); err == nil {
		go func() { _ = cmd.Wait() }()
	}
}
