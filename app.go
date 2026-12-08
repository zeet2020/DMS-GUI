package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/png"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	dmslib "github.com/anacrolix/dms/dlna/dms"
	"github.com/anacrolix/dms/rrcache"
	"github.com/wailsapp/wails/v3/pkg/application"
)

const dmsVersion = "anacrolix/dms v1.9.1 (embedded)"

// appVersion comes from build/config.yml, the file Wails already propagates
// into every package manifest, so a version bump only touches one place.
var appVersion = func() string {
	if m := regexp.MustCompile(`(?m)^\s+version:\s*"([^"]+)"`).FindSubmatch(buildConfig); m != nil {
		return string(m[1])
	}
	return "dev"
}()

// Config mirrors the dms command-line flags that the GUI exposes.
type Config struct {
	Paths            []string `json:"paths"`
	HTTPPort         string   `json:"httpPort"`
	FriendlyName     string   `json:"friendlyName"`
	Ifname           string   `json:"ifname"`
	AllowedIps       string   `json:"allowedIps"`
	DeviceIcon       string   `json:"deviceIcon"`
	FFprobeCachePath string   `json:"ffprobeCachePath"`
	ForceTranscodeTo string   `json:"forceTranscodeTo"`
	IgnoreHidden     bool     `json:"ignoreHidden"`
	IgnoreUnreadable bool     `json:"ignoreUnreadable"`
	NoProbe          bool     `json:"noProbe"`
	NoTranscode      bool     `json:"noTranscode"`
	AutoStartServer  bool     `json:"autoStartServer"`
}

// Tools reports which external media tools are available on PATH. dms needs
// ffprobe for media probing and ffmpeg for transcoding.
type Tools struct {
	Ffmpeg  bool `json:"ffmpeg"`
	Ffprobe bool `json:"ffprobe"`
}

// App struct holds the embedded dms server and the Wails application handle.
type App struct {
	app       *application.App
	mu        sync.Mutex
	srv       *dmslib.Server
	done      chan struct{} // closed once the Run goroutine has saved the cache
	running   bool
	logw      *logEmitter
	cache     *fileCache
	cachePath string
}

// NewApp creates a new App application struct
func NewApp() *App {
	a := &App{}
	a.logw = &logEmitter{app: a}
	return a
}

// ServiceStartup is the Wails v3 service lifecycle hook. It captures the running
// application handle so the service can emit events and open native dialogs.
func (a *App) ServiceStartup(ctx context.Context, options application.ServiceOptions) error {
	a.app = application.Get()
	return nil
}

// ServiceShutdown stops the dms server when the application exits.
func (a *App) ServiceShutdown() error {
	return a.StopServer()
}

// ServerInfo reports the app version and the embedded dms version.
func (a *App) ServerInfo() string {
	return "v" + appVersion + " · " + dmsVersion
}

// GetDefaults returns sensible starting values for the form.
func (a *App) GetDefaults() Config {
	home, _ := os.UserHomeDir()
	return Config{
		Paths:            []string{home},
		HTTPPort:         ":1338",
		FFprobeCachePath: filepath.Join(home, ".dms-ffprobe-cache"),
	}
}

// settingsPath returns the JSON file where the form configuration is persisted,
// e.g. ~/.config/dms-gui/config.json on Linux.
func settingsPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "dms-gui", "config.json"), nil
}

// LoadConfig returns the last saved form configuration, falling back to
// GetDefaults when nothing has been saved yet (or the file is unreadable).
func (a *App) LoadConfig() Config {
	path, err := settingsPath()
	if err != nil {
		return a.GetDefaults()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return a.GetDefaults()
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return a.GetDefaults()
	}
	// Configs saved before multi-folder support hold a single "path".
	if len(cfg.Paths) == 0 {
		var legacy struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(data, &legacy) == nil && legacy.Path != "" {
			cfg.Paths = []string{legacy.Path}
		}
	}
	return cfg
}

// SaveConfig persists the current form configuration so it can be restored on
// the next launch. The write is atomic (temp file + rename).
func (a *App) SaveConfig(cfg Config) error {
	path, err := settingsPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(path, data, 0o644)
}

// IsAutoLaunchEnabled reports whether the app is registered to launch at login.
// The OS autostart artifact (file or registry value) is the source of truth.
func (a *App) IsAutoLaunchEnabled() bool {
	enabled, err := isAutoLaunchEnabled()
	if err != nil {
		return false
	}
	return enabled
}

// SetAutoLaunch registers or removes the OS autostart entry for this app.
func (a *App) SetAutoLaunch(enable bool) error {
	return setAutoLaunch(enable)
}

// atomicWriteFile writes data to path via a temp file + rename so a reader never
// sees a partially written file.
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), perm); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ListInterfaces returns the names of usable network interfaces for SSDP.
func (a *App) ListInterfaces() []string {
	out := []string{}
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, i := range ifaces {
		if i.Flags&net.FlagLoopback != 0 || i.Flags&net.FlagUp == 0 {
			continue
		}
		out = append(out, i.Name)
	}
	sort.Strings(out)
	return out
}

// SelectDirectory opens a native folder picker and returns the chosen path.
func (a *App) SelectDirectory() (string, error) {
	return a.app.Dialog.OpenFile().
		CanChooseDirectories(true).
		CanChooseFiles(false).
		SetTitle("Select media folder to share").
		PromptForSingleSelection()
}

// CheckTools reports whether ffmpeg/ffprobe are on PATH so the UI can disable
// transcoding/probing options when the tools are missing.
func (a *App) CheckTools() Tools {
	t := Tools{}
	if _, err := exec.LookPath("ffmpeg"); err == nil {
		t.Ffmpeg = true
	}
	if _, err := exec.LookPath("ffprobe"); err == nil {
		t.Ffprobe = true
	}
	return t
}

// SelectIconFile opens a native picker limited to PNG images for the device icon.
func (a *App) SelectIconFile() (string, error) {
	return a.app.Dialog.OpenFile().
		CanChooseFiles(true).
		AddFilter("PNG images (*.png)", "*.png").
		SetTitle("Select device icon (PNG)").
		PromptForSingleSelection()
}

// IsRunning reports whether the embedded server is currently active.
func (a *App) IsRunning() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running
}

// StartServer builds and starts an in-process dms server from cfg. The server
// runs in its own goroutine; lifecycle changes emit "dms:status" and all dms
// log output is forwarded to the frontend via "dms:log".
func (a *App) StartServer(cfg Config) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.running {
		return fmt.Errorf("server already running")
	}
	var paths []string
	for _, p := range cfg.Paths {
		if p = strings.TrimSpace(p); p != "" {
			paths = append(paths, filepath.Clean(p))
		}
	}
	if len(paths) == 0 {
		return fmt.Errorf("no media folder selected")
	}

	// Probing/transcoding shell out to ffprobe/ffmpeg; force them off when the
	// tools are missing (the UI does this too, but the tray start doesn't).
	tools := a.CheckTools()
	cfg.NoProbe = cfg.NoProbe || !tools.Ffprobe
	cfg.NoTranscode = cfg.NoTranscode || !tools.Ffmpeg

	port := strings.TrimSpace(cfg.HTTPPort)
	if port == "" {
		port = ":1338"
	} else if !strings.Contains(port, ":") {
		port = ":" + port // "1338" -> ":1338"
	}

	base, err := net.Listen("tcp", port)
	if err != nil {
		return fmt.Errorf("cannot listen on %q: %w", port, err)
	}

	// dms only enforces AllowedIpNets on the SOAP control endpoint, leaving
	// media streaming and the device descriptions open to any IP. Filter at the
	// accept layer instead so the allow-list covers every endpoint, and log each
	// connection so it is visible in the server log.
	allowAll := strings.TrimSpace(cfg.AllowedIps) == ""
	ipNets := makeIpNets(cfg.AllowedIps)
	listener := &ipFilterListener{
		Listener: base,
		nets:     ipNets,
		allowAll: allowAll,
		localIPs: interfaceIPs(cfg.Ifname),
		logf:     func(format string, args ...interface{}) { fmt.Fprintf(a.logw, ">>> "+format+"\n", args...) },
	}
	if allowAll {
		fmt.Fprintf(a.logw, ">>> allowed clients: ALL (no restriction)\n")
	} else {
		fmt.Fprintf(a.logw, ">>> allowed clients: %s\n", strings.TrimSpace(cfg.AllowedIps))
	}

	logger := slog.New(slog.NewTextHandler(a.logw, &slog.HandlerOptions{Level: slog.LevelDebug}))
	// Some dms packages (ssdp, transcode) log via the global slog logger
	// rather than Server.Logger; route those into the GUI log too.
	slog.SetDefault(logger)

	cache := newFileCache()
	if cfg.FFprobeCachePath != "" {
		if err := cache.load(cfg.FFprobeCachePath); err != nil && !os.IsNotExist(err) {
			a.emitLog(fmt.Sprintf(">>> ffprobe cache not loaded: %v", err))
		}
	}

	srv := &dmslib.Server{
		Logger:           logger,
		Interfaces:       pickInterfaces(cfg.Ifname),
		HTTPConn:         listener,
		FriendlyName:     cfg.FriendlyName,
		RootObjectPath:   paths[0],
		FFProbeCache:     cache,
		NoTranscode:      cfg.NoTranscode,
		ForceTranscodeTo: cfg.ForceTranscodeTo,
		NoProbe:          cfg.NoProbe,
		IgnoreHidden:     cfg.IgnoreHidden,
		IgnoreUnreadable: cfg.IgnoreUnreadable,
		// ipFilterListener already enforces the allow list on every connection
		// (including IPv6 clients matched by MAC), so dms's own SOAP-only check
		// must not re-reject what the listener admitted.
		AllowedIpNets:  makeIpNets(""),
		NotifyInterval: 30 * time.Second,
	}

	// dms resolves transcode paths against a single on-disk root
	// (filepath.Join(rootPath, path)), so with several folders it would hand
	// ffmpeg virtual paths that don't exist. Serve them through multiFS and
	// stream originals only.
	if len(paths) > 1 {
		srv.FS = newMultiFS(paths)
		srv.NoTranscode = true
		srv.ForceTranscodeTo = ""
		if !cfg.NoTranscode {
			a.emitLog(">>> transcoding disabled: not supported with multiple folders")
		}
	}

	if cfg.DeviceIcon != "" {
		if icons, err := buildIcons(cfg.DeviceIcon); err != nil {
			a.emitLog(fmt.Sprintf(">>> device icon ignored: %v", err))
		} else {
			srv.Icons = icons
		}
	}

	if err := srv.Init(); err != nil {
		_ = listener.Close()
		return fmt.Errorf("failed to init dms server: %w", err)
	}

	a.srv = srv
	a.cache = cache
	a.cachePath = cfg.FFprobeCachePath
	a.running = true
	done := make(chan struct{})
	a.done = done

	go func() {
		defer close(done)
		runErr := srv.Run()

		a.mu.Lock()
		a.running = false
		a.srv = nil
		path := a.cachePath
		a.mu.Unlock()

		if path != "" {
			if err := cache.save(path); err != nil {
				a.emitLog(fmt.Sprintf(">>> ffprobe cache not saved: %v", err))
			}
		}

		msg := "Server stopped"
		if runErr != nil {
			msg = fmt.Sprintf("Server stopped: %v", runErr)
		}
		a.emitStatus(false, msg)
	}()

	a.emitStatus(true, fmt.Sprintf("Serving %s on %s", strings.Join(paths, ", "), port))
	return nil
}

// StopServer closes the embedded server, which unblocks its Run goroutine.
func (a *App) StopServer() error {
	a.mu.Lock()
	// Take ownership so a second Stop (tray + window, Quit) can't call
	// srv.Close twice — dms closes a channel there and would panic.
	srv, done := a.srv, a.done
	a.srv = nil
	a.mu.Unlock()

	if srv == nil {
		return nil
	}
	err := srv.Close()
	// Wait (outside mu, which the Run goroutine needs) for the ffprobe cache
	// to be saved, so Quit right after Stop doesn't lose it.
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	return err
}

// emitLog forwards a single log line to the frontend as a "dms:log" event.
func (a *App) emitLog(line string) {
	if a.app != nil {
		a.app.Event.Emit("dms:log", line)
	}
}

func (a *App) emitStatus(running bool, message string) {
	if a.app == nil {
		return
	}
	a.app.Event.Emit("dms:status", map[string]interface{}{
		"running": running,
		"message": message,
	})
}

// logEmitter is an io.Writer that splits dms log output into lines and forwards
// each completed line to the frontend as a "dms:log" event.
type logEmitter struct {
	app *App
	mu  sync.Mutex
	buf []byte
}

func (w *logEmitter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		line := string(bytes.TrimRight(w.buf[:i], "\r"))
		w.buf = append(w.buf[:0], w.buf[i+1:]...)
		if line != "" {
			w.app.emitLog(line)
		}
	}
	return len(p), nil
}

// fileCache is the ffprobe result cache. It mirrors dms's own implementation: a
// size-bounded RR cache that persists to a JSON file (the -fFprobeCachePath flag)
// so probe results survive restarts. Get/Set satisfy dmslib.Cache.
type fileCache struct {
	mu sync.Mutex
	c  *rrcache.RRCache
}

func newFileCache() *fileCache {
	return &fileCache{c: rrcache.New(64 << 20)}
}

func (fc *fileCache) Get(key interface{}) (interface{}, bool) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.c.Get(key)
}

func (fc *fileCache) Set(key, value interface{}) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	var size int64
	for _, v := range []interface{}{key, value} {
		if b, err := json.Marshal(v); err == nil {
			size += int64(len(b))
		}
	}
	fc.c.Set(key, value, size)
}

// load reads cached items previously written by save.
func (fc *fileCache) load(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	var items []dmslib.FfprobeCacheItem
	if err := json.NewDecoder(f).Decode(&items); err != nil {
		return err
	}
	for _, it := range items {
		fc.Set(it.Key, it.Value)
	}
	return nil
}

// save atomically writes the current cache contents to path.
func (fc *fileCache) save(path string) error {
	fc.mu.Lock()
	items := fc.c.Items()
	fc.mu.Unlock()

	data, err := json.Marshal(items)
	if err != nil {
		return err
	}
	return atomicWriteFile(path, data, 0o644)
}

// pickInterfaces replicates dms's interface selection: a named interface, or
// all interfaces that are up with a positive MTU.
func pickInterfaces(name string) []net.Interface {
	var ifs []net.Interface
	if name == "" {
		ifs, _ = net.Interfaces()
	} else if i, err := net.InterfaceByName(name); err == nil && i != nil {
		ifs = append(ifs, *i)
	}

	out := make([]net.Interface, 0, len(ifs))
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.MTU <= 0 {
			continue
		}
		out = append(out, i)
	}
	return out
}

// makeIpNets parses a comma-separated allow list. Blank means allow everything,
// matching dms's own default behaviour.
func makeIpNets(s string) []*net.IPNet {
	var nets []*net.IPNet
	if len(s) < 1 {
		_, v4, _ := net.ParseCIDR("0.0.0.0/0")
		_, v6, _ := net.ParseCIDR("::/0")
		return append(nets, v4, v6)
	}
	for _, el := range strings.Split(s, ",") {
		token := strings.TrimSpace(el)
		if token == "" {
			continue
		}
		if ip := net.ParseIP(token); ip != nil {
			// single host: /32 for IPv4, /128 for IPv6.
			suffix := "/32"
			if ip.To4() == nil {
				suffix = "/128"
			}
			if _, ipnet, err := net.ParseCIDR(token + suffix); err == nil {
				nets = append(nets, ipnet)
			}
		} else if _, ipnet, err := net.ParseCIDR(token); err == nil {
			nets = append(nets, ipnet)
		}
	}
	return nets
}

// ipFilterListener rejects connections whose remote IP is not in the allow
// list, before they reach any HTTP handler. Each connection is logged.
type ipFilterListener struct {
	net.Listener
	nets     []*net.IPNet
	allowAll bool
	// localIPs, when non-nil, restricts which local addresses may accept
	// connections: the listener binds all interfaces, so without this a chosen
	// interface would only limit SSDP, not who can reach the HTTP port.
	localIPs []net.IP
	logf     func(string, ...interface{})
}

// interfaceIPs returns the addresses of the named interface, or nil (no
// restriction) for auto/unknown.
func interfaceIPs(name string) []net.IP {
	if name == "" {
		return nil
	}
	i, err := net.InterfaceByName(name)
	if err != nil {
		return nil
	}
	addrs, err := i.Addrs()
	if err != nil {
		return nil
	}
	var ips []net.IP
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			ips = append(ips, n.IP)
		}
	}
	return ips
}

func connIP(addr net.Addr) net.IP {
	host, _, _ := net.SplitHostPort(addr.String())
	if i := strings.IndexByte(host, '%'); i >= 0 { // strip IPv6 zone
		host = host[:i]
	}
	return net.ParseIP(host)
}

func (l *ipFilterListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ip := connIP(c.RemoteAddr())
		host := ip.String()
		// Loopback is always allowed, unlogged: dms (1.8+) runs ffprobe against
		// its own HTTP server at 127.0.0.1 once per file, so denying it breaks
		// media probing and logging it floods the log.
		if ip.IsLoopback() {
			return c, nil
		}
		if l.localIPs != nil && !slices.ContainsFunc(l.localIPs, connIP(c.LocalAddr()).Equal) {
			l.logf("access DENY  %s (not on selected interface)", host)
			_ = c.Close()
			continue
		}
		if l.allowAll || ipInNets(ip, l.nets) || ipv6AllowedByMAC(ip, l.nets) {
			l.logf("access ALLOW %s", host)
			return c, nil
		}
		l.logf("access DENY  %s", host)
		_ = c.Close()
	}
}

func ipInNets(ip net.IP, nets []*net.IPNet) bool {
	if ip == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// ipv6AllowedByMAC admits an IPv6 client whose MAC also owns an allowed IPv4
// address. dms advertises over IPv6 SSDP too, so a TV allow-listed by its IPv4
// address may connect from its IPv6 address instead.
// ponytail: neighbor table is only IPv6-aware on Linux (`ip neigh`); macOS
// (`ndp -an`) and Windows (`netsh interface ipv6 show neighbors`) need their own readers.
func ipv6AllowedByMAC(ip net.IP, nets []*net.IPNet) bool {
	if ip == nil || ip.To4() != nil {
		return false
	}
	entries, err := cachedARPTable()
	if err != nil {
		return false
	}
	return macSharesAllowedIP(ip, entries, nets)
}

// neighCache holds the neighbor table briefly: Accept is serial, and a TV
// opens many IPv6 connections in a burst, so forking `ip neigh` for each one
// would stall every other client.
var neighCache struct {
	sync.Mutex
	at      time.Time
	entries []arpEntry
}

func cachedARPTable() ([]arpEntry, error) {
	neighCache.Lock()
	defer neighCache.Unlock()
	if time.Since(neighCache.at) < 5*time.Second {
		return neighCache.entries, nil
	}
	entries, err := readARPTable()
	if err != nil {
		return nil, err
	}
	neighCache.at, neighCache.entries = time.Now(), entries
	return entries, nil
}

func macSharesAllowedIP(ip net.IP, entries []arpEntry, nets []*net.IPNet) bool {
	var mac string
	for _, e := range entries {
		if ip.Equal(net.ParseIP(e.IP)) {
			mac = e.MAC
			break
		}
	}
	if mac == "" {
		return false
	}
	for _, e := range entries {
		if e.MAC == mac && ipInNets(net.ParseIP(e.IP), nets) {
			return true
		}
	}
	return false
}

// buildIcons loads a PNG file and wraps it as a single dms device icon. The
// width/height are read from the PNG header so the UPnP IconList advertises the
// real dimensions.
func buildIcons(path string) ([]dmslib.Icon, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("not a valid PNG: %w", err)
	}
	return []dmslib.Icon{{
		Width:    cfg.Width,
		Height:   cfg.Height,
		Depth:    8,
		Mimetype: "image/png",
		Bytes:    data,
	}}, nil
}
