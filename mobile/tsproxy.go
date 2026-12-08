package tsproxy

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	tsp "github.com/0xKrito/tailscale-socks5-Android/tsproxy"
	"tailscale.com/ipn"
	"tailscale.com/tsnet"
)

func init() {
	if dir := os.Getenv("HOME"); dir != "" {
		os.Setenv("TMPDIR", filepath.Join(dir, "tsnet.tsproxy", "tmp"))
		os.Setenv("TS_LOGS_DIR", filepath.Join(dir, "tsnet.tsproxy", "logs"))
	} else {
		os.Setenv("TMPDIR", "/data/local/tmp")
		os.Setenv("TS_LOGS_DIR", "/data/local/tmp/tslogs")
	}
	// Android 没有 /etc/localtime，Go 回退到 UTC
	// 需要同时设 TZ (时区名) 和 ZONEINFO (zoneinfo 数据目录)
	if tz := os.Getenv("TZ"); tz == "" {
		// Try multiple Android timezone sources
		for _, p := range []string{
			"/data/misc/zoneinfo/current",
			"/system/usr/share/zoneinfo/current",
			"/persist/time/zone",
			"/etc/timezone",
		} {
			if link, err := os.Readlink(p); err == nil && link != "" {
				os.Setenv("TZ", link)
				break
			}
			if data, err := os.ReadFile(p); err == nil {
				tzStr := strings.TrimSpace(string(data))
				if tzStr != "" {
					os.Setenv("TZ", tzStr)
					break
				}
			}
		}
		// Last resort: parse persist.sys.timezone from build.prop
		if os.Getenv("TZ") == "" {
			if data, err := os.ReadFile("/system/build.prop"); err == nil {
				for _, line := range strings.Split(string(data), "\n") {
					line = strings.TrimSpace(line)
					if strings.HasPrefix(line, "persist.sys.timezone=") {
						os.Setenv("TZ", strings.TrimPrefix(line, "persist.sys.timezone="))
						break
					}
				}
			}
		}
	}

	// Set ZONEINFO so Go can find the timezone data files on Android
	for _, zidir := range []string{
		"/data/misc/zoneinfo",
		"/system/usr/share/zoneinfo",
	} {
		if info, err := os.Stat(zidir); err == nil && info.IsDir() {
			os.Setenv("ZONEINFO", zidir)
			break
		}
	}

	log.Println("[init] TZ =", os.Getenv("TZ"), "ZONEINFO =", os.Getenv("ZONEINFO"))

	// Load timezone location for log timestamps
	// time.Local is already initialized by Go runtime before init() runs,
	// so setting TZ env var won't affect time.Now(). We must load explicitly.
	if tz := os.Getenv("TZ"); tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			localTZ = loc
			log.Println("[init] Loaded timezone:", tz)
		} else {
			log.Println("[init] Failed to load timezone:", err)
		}
	}
	if localTZ == nil {
		localTZ = time.Local // fallback to whatever Go detected
	}
}

// global state
var (
	mu       sync.Mutex
	server   *tsnet.Server
	proxy    *tsp.TsProxy
	running  bool
	loginURL string
	logBuf   = newLogBuffer(300)
	localTZ  *time.Location

	// 自愈重启需要记住本次启动参数
	lastHostname string
	lastTsDir    string
)

type logBuffer struct {
	mu   sync.Mutex
	msgs []string
	max  int
	fn   func(string)
}

func newLogBuffer(max int) *logBuffer { return &logBuffer{max: max} }

func (lb *logBuffer) write(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	ts := time.Now().In(currentTZ()).Format("15:04:05.000")
	timestamped := fmt.Sprintf("[%s] %s", ts, msg)
	lb.mu.Lock()
	lb.msgs = append(lb.msgs, timestamped)
	if len(lb.msgs) > lb.max {
		lb.msgs = lb.msgs[len(lb.msgs)-lb.max:]
	}
	fn := lb.fn
	lb.mu.Unlock()
	log.Println(msg) // logcat already has timestamps
	if fn != nil {
		fn(timestamped)
	}
}

func (lb *logBuffer) clear() {
	lb.mu.Lock()
	lb.msgs = nil
	lb.mu.Unlock()
}

func (lb *logBuffer) snapshot() []string {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	out := make([]string, len(lb.msgs))
	copy(out, lb.msgs)
	return out
}

func dataDir(hostname string) string {
	if d := os.Getenv("HOME"); d != "" {
		return filepath.Join(d, "tsnet.tsproxy", hostname)
	}
	return "/data/local/tmp/tsnet.tsproxy/" + hostname
}

func Start(socksAddr, hostname, tsnetDir string) string {
	mu.Lock()
	defer mu.Unlock()

	if running {
		logBuf.write("Already running")
		return ""
	}

	if socksAddr == "" {
		socksAddr = "127.0.0.1:1080"
	}
	if hostname == "" {
		hostname = "ts-proxy-android"
	}

	if tsnetDir == "" || tsnetDir == "DEFAULT" {
		tsnetDir = dataDir(hostname)
	}

	logBuf.write("Starting socks=%s host=%s dir=%s", socksAddr, hostname, tsnetDir)

	// 记住参数，供 watchdog 自动重启使用
	lastHostname, lastTsDir = hostname, tsnetDir

	if err := os.MkdirAll(tsnetDir, 0755); err != nil {
		return "ERROR: Cannot create dir: " + err.Error()
	}

	logsDir := filepath.Join(tsnetDir, "logs")
	tmpDir := filepath.Join(tsnetDir, "tmp")
	for _, d := range []string{logsDir, tmpDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			return "ERROR: Cannot create " + d + ": " + err.Error()
		}
	}
	os.Setenv("TS_LOGS_DIR", logsDir)
	os.Setenv("TMPDIR", tmpDir)
	logBuf.write("Env: TS_LOGS_DIR=%s TMPDIR=%s", logsDir, tmpDir)

	logBuf.write("Testing net.Listen on %s...", socksAddr)

	// 旧实例可能还在释放端口：最多轮询等待 5 秒
	var testListener net.Listener
	var err error
	for i := 0; i < 25; i++ {
		testListener, err = net.Listen("tcp", socksAddr)
		if err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		logBuf.write("net.Listen FAILED after retry: %v", err)
		return "ERROR: Cannot bind " + socksAddr + ": " + err.Error()
	}
	logBuf.write("net.Listen OK, closing test listener")
	testListener.Close()

	srv := &tsnet.Server{
		Hostname: hostname,
		Dir:      tsnetDir,
		Port:     41641, // 固定 UDP 监听端口，减少对端 NAT 映射反复失效
		Logf: func(format string, args ...any) {
			logBuf.write("[tsnet] "+format, args...)
		},
	}

	go bootServer(srv, socksAddr)
	startWatchdog(socksAddr)
	startKeepalive()

	return ""
}

func bootServer(srv *tsnet.Server, socksAddr string) {
	defer func() {
		if r := recover(); r != nil {
			logBuf.write("PANIC: %v", r)
		}
	}()

	logBuf.write("Step 1: Initializing tsnet...")
	if err := srv.Start(); err != nil {
		logBuf.write("srv.Start error: %v", err)
		return
	}
	logBuf.write("Step 1: Done")

	go func() {
		logBuf.write("Watching for login URL...")
		lc, err := srv.LocalClient()
		if err != nil {
			logBuf.write("LocalClient (watch): %v", err)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		watcher, err := lc.WatchIPNBus(ctx, ipn.NotifyInitialState)
		if err != nil {
			logBuf.write("WatchIPNBus error: %v", err)
			return
		}
		defer watcher.Close()
		for {
			n, err := watcher.Next()
			if err != nil {
				logBuf.write("Watcher done: %v", err)
				return
			}
			if url := n.BrowseToURL; url != nil && *url != "" {
				mu.Lock()
				loginURL = *url
				mu.Unlock()
				logBuf.write("LOGIN URL: %s", *url)
				return
			}
			if n.State != nil && *n.State == ipn.Running {
				logBuf.write("State=Running, no auth needed")
				return
			}
		}
	}()

	logBuf.write("Step 2: Creating TsProxy (will wait for auth)...")
	p, err := tsp.NewTsProxy(srv, 1100, 330, true)
	if err != nil {
		logBuf.write("NewTsProxy error: %v", err)
		return
	}
	logBuf.write("Step 2: TsProxy created")

	tsp.SetSocksLogf(logBuf.write)

	logBuf.write("Step 3: Serving SOCKS5 on %s", socksAddr)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logBuf.write("SOCKS panic: %v", r)
			}
		}()
		logBuf.write("About to call p.ServeSOCKS(%s, ...)", socksAddr)
		p.ServeSOCKS(socksAddr, "", "", "", "")
		logBuf.write("p.ServeSOCKS returned")
	}()

	time.Sleep(500 * time.Millisecond)

	logBuf.write("Verifying SOCKS5 port...")
	verifyConn, err := net.DialTimeout("tcp", socksAddr, 2*time.Second)
	if err != nil {
		logBuf.write("WARNING: Cannot connect to SOCKS5: %v", err)
	} else {
		verifyConn.Close()
		logBuf.write("SOCKS5 port is listening")
	}

	mu.Lock()
	server = srv
	proxy = p
	running = true
	loginURL = ""
	mu.Unlock()
	logBuf.write("ts-proxy is running!")
}

func GetLoginURL() string {
	mu.Lock()
	defer mu.Unlock()
	return loginURL
}

func Stop() {
	stopWatchdog()

	mu.Lock()

	if !running && server == nil {
		mu.Unlock()
		logBuf.write("Not running")
		return
	}
	logBuf.write("Stopping...")

	// Close tsnet server first (releases its network resources)
	srv := server
	server = nil
	proxy = nil
	running = false
	mu.Unlock()

	if srv != nil {
		srv.Close()
		logBuf.write("tsnet closed")
	}

	// Shut down SOCKS5 server synchronously (closes TCP+UDP listeners, frees port)
	// Must wait for this to finish before next Start() can bind the port
	tsp.StopSocks5()

	logBuf.write("Stopped")
}

func IsRunning() bool {
	mu.Lock()
	defer mu.Unlock()
	return running
}

func GetTailscaleIP() string {
	mu.Lock()
	defer mu.Unlock()
	if server == nil {
		return ""
	}
	lc, err := server.LocalClient()
	if err != nil {
		return ""
	}
	st, err := lc.Status(context.Background())
	if err != nil {
		return ""
	}
	for _, ip := range st.Self.TailscaleIPs {
		if ip.Is4() {
			return ip.String()
		}
	}
	return ""
}

// GetLogs returns all accumulated log messages as a single string.
func GetLogs() string {
	return strings.Join(logBuf.snapshot(), "\n")
}

// ClearLogs removes all log messages.
func ClearLogs() {
	logBuf.clear()
}

func SetLogCallback(fn func(string)) {
	logBuf.mu.Lock()
	defer logBuf.mu.Unlock()
	logBuf.fn = fn
}

// ---------- 时区修正（Android 没有 /etc/localtime，Go 会退回 UTC） ----------

// tzMu 保护 localTZ，避免日志 goroutine 与 Java 调用并发读写。
var tzMu sync.RWMutex

// currentTZ 返回日志该使用的时区，永不返回 nil。
func currentTZ() *time.Location {
	tzMu.RLock()
	loc := localTZ
	tzMu.RUnlock()
	if loc == nil {
		return time.Local
	}
	return loc
}

func setLocalTZ(loc *time.Location, source string) {
	if loc == nil {
		return
	}
	tzMu.Lock()
	localTZ = loc
	tzMu.Unlock()
	os.Setenv("TZ", loc.String())
	log.Printf("[tz] using %q (source=%s)", loc.String(), source)
}

// SetTimeZoneID 由 Android 侧（TsProxyService）在启动代理时调用。
// id 是 IANA 名称，如 "Asia/Shanghai"；offsetMinutes 是当前 UTC 偏移（分钟），
// 当 id 不是合法 IANA 名称（例如某些 ROM 返回 "GMT+08:00"）时用它兜底。
func SetTimeZoneID(id string, offsetMinutes int) {
	if loc, err := time.LoadLocation(id); err == nil {
		setLocalTZ(loc, "java:"+id)
		return
	}
	name := id
	if name == "" {
		name = "Local"
	}
	setLocalTZ(time.FixedZone(name, offsetMinutes*60), "java-offset")
}

// ---------- 稳定性增强：连接自愈 ----------

var (
	wdMu     sync.Mutex
	wdCancel chan struct{}
)

// startWatchdog 每 30 秒自检一次 SOCKS5 端口；连续 3 次连不上就自动重启隧道。
// 平时不打印任何日志，只在自检失败/重启时输出。
func startWatchdog(socksAddr string) {
	wdMu.Lock()
	if wdCancel != nil {
		wdMu.Unlock()
		return
	}
	cancel := make(chan struct{})
	wdCancel = cancel
	wdMu.Unlock()

	go func() {
		defer func() {
			wdMu.Lock()
			if wdCancel == cancel {
				wdCancel = nil
			}
			wdMu.Unlock()
		}()

		failStreak := 0
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-cancel:
				return
			case <-ticker.C:
			}

			if !IsRunning() {
				continue
			}

			conn, err := net.DialTimeout("tcp", socksAddr, 3*time.Second)
			if err == nil {
				conn.Close()
				failStreak = 0
				continue
			}

			failStreak++
			logBuf.write("watchdog: SOCKS5 自检失败 (%d/3): %v", failStreak, err)
			if failStreak < 3 {
				continue
			}

			failStreak = 0
			logBuf.write("watchdog: 连续自检失败，自动重启隧道…")
			softRestart(socksAddr)
		}
	}()
}

func stopWatchdog() {
	wdMu.Lock()
	if wdCancel != nil {
		close(wdCancel)
		wdCancel = nil
	}
	wdMu.Unlock()
}

// softRestart 在 Go 内部完成一次「停 → 等端口释放 → 起」，供自愈使用。
func softRestart(socksAddr string) {
	mu.Lock()
	srv := server
	host, dir := lastHostname, lastTsDir
	server, proxy, running, loginURL = nil, nil, false, ""
	mu.Unlock()

	if srv != nil {
		srv.Close()
	}
	tsp.StopSocks5()

	for i := 0; i < 25; i++ {
		ln, err := net.Listen("tcp", socksAddr)
		if err == nil {
			ln.Close()
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	if msg := Start(socksAddr, host, dir); msg != "" {
		logBuf.write("watchdog: 重启失败: %s", msg)
	} else {
		logBuf.write("watchdog: 已自动重启")
	}
}

// ---------- 隧道保活探针（可配置：间隔 + 自定义目标） ----------

var (
	kaMu       sync.Mutex
	kaInterval int
	kaLoaded   bool
	kaStarted  bool
	kaFail     int
)

func keepaliveConfPath() string {
	mu.Lock()
	d := lastTsDir
	mu.Unlock()
	if d == "" {
		return ""
	}
	return filepath.Join(d, "keepalive.conf")
}

func keepaliveTargetsPath() string {
	mu.Lock()
	d := lastTsDir
	mu.Unlock()
	if d == "" {
		return ""
	}
	return filepath.Join(d, "keepalive.targets")
}

func loadKeepaliveInterval() int {
	p := keepaliveConfPath()
	if p == "" {
		return 120
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return 120
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n < 0 {
		return 120
	}
	return n
}

// GetKeepaliveInterval 返回当前保活间隔（秒）；0 表示关闭，默认 120。
func GetKeepaliveInterval() int {
	kaMu.Lock()
	defer kaMu.Unlock()
	if !kaLoaded {
		kaInterval = loadKeepaliveInterval()
		kaLoaded = true
	}
	return kaInterval
}

// SetKeepaliveInterval 设置保活间隔（秒）；传 0 即关闭。
func SetKeepaliveInterval(seconds int) {
	if seconds < 0 {
		seconds = 0
	}
	kaMu.Lock()
	kaInterval = seconds
	kaLoaded = true
	kaMu.Unlock()

	if p := keepaliveConfPath(); p != "" {
		if err := os.WriteFile(p, []byte(strconv.Itoa(seconds)), 0644); err != nil {
			logBuf.write("keepalive: 保存配置失败: %v", err)
		}
	}
	if seconds == 0 {
		logBuf.write("keepalive: 已关闭")
	} else {
		logBuf.write("keepalive: 间隔设为 %d 秒", seconds)
	}
}

// GetKeepaliveTargets 返回自定义探测目标；空字符串表示「全部在线设备」。
func GetKeepaliveTargets() string {
	p := keepaliveTargetsPath()
	if p == "" {
		return ""
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// SetKeepaliveTargets 保存自定义目标。支持逗号/分号/空格/换行分隔，
// 可写 100.x.x.x 或 100.x.x.x:端口（不写端口默认用 1）。
// 传空字符串表示恢复「打全部在线设备」。
func SetKeepaliveTargets(s string) {
	p := keepaliveTargetsPath()
	if p == "" {
		logBuf.write("keepalive: 数据目录未就绪，暂时无法保存目标")
		return
	}
	s = strings.TrimSpace(s)
	if err := os.WriteFile(p, []byte(s), 0644); err != nil {
		logBuf.write("keepalive: 保存目标失败: %v", err)
		return
	}
	if s == "" {
		logBuf.write("keepalive: 探测目标 = 全部在线设备")
	} else {
		logBuf.write("keepalive: 探测目标 = %s", s)
	}
}

// parseTargets 把用户输入的文本拆成 addr:port 列表。
func parseTargets(s string) []string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ';' || r == '，' || r == '；' ||
			r == ' ' || r == '\n' || r == '\r' || r == '\t'
	})
	var out []string
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(f); err != nil {
			f = net.JoinHostPort(f, "1")
		}
		out = append(out, f)
	}
	return out
}

func startKeepalive() {
	kaMu.Lock()
	if kaStarted {
		kaMu.Unlock()
		return
	}
	kaStarted = true
	kaMu.Unlock()

	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		last := time.Now()
		for range ticker.C {
			if !IsRunning() {
				last = time.Now()
				continue
			}
			iv := GetKeepaliveInterval()
			if iv <= 0 {
				last = time.Now()
				continue
			}
			if time.Since(last) < time.Duration(iv)*time.Second {
				continue
			}
			last = time.Now()
			probeRound()
		}
	}()
}

// probeRound 按当前配置执行一轮探测：
//   - 填了自定义目标 → 只打这些；
//   - 留空 → 打 tailnet 里全部在线设备（最多 16 台）。
func probeRound() {
	mu.Lock()
	srv := server
	mu.Unlock()
	if srv == nil {
		return
	}

	var targets []string
	if custom := GetKeepaliveTargets(); custom != "" {
		targets = parseTargets(custom)
	} else {
		lc, err := srv.LocalClient()
		if err != nil {
			return
		}
		st, err := lc.Status(context.Background())
		if err != nil {
			return
		}
		for _, ps := range st.Peer {
			if ps == nil || !ps.Online {
				continue
			}
			for _, ip := range ps.TailscaleIPs {
				if ip.Is4() {
					targets = append(targets, net.JoinHostPort(ip.String(), "1"))
					break
				}
			}
			if len(targets) >= 16 {
				break
			}
		}
	}

	if len(targets) == 0 {
		return
	}
	for _, t := range targets {
		probeOne(srv, t)
	}
}

// probeOne 对单个目标做一次极小的 TCP 连接。
// 拿到任何 TCP 层回应（含 refused/reset）都算"通道通"；
// 超时也算完成——因为包已经发出，刷新 NAT 和加密会话的目的已达成。
func probeOne(srv *tsnet.Server, addr string) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	conn, err := srv.Dial(ctx, "tcp", addr)
	if err == nil {
		conn.Close()
		kaResultOK()
		return
	}
	msg := err.Error()
	if strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "reset by peer") ||
		strings.Contains(msg, "deadline exceeded") {
		kaResultOK()
		return
	}
	kaResultFail(fmt.Errorf("%s: %w", addr, err))
}

func kaResultOK() {
	kaMu.Lock()
	recovered := kaFail > 0
	kaFail = 0
	kaMu.Unlock()
	if recovered {
		logBuf.write("keepalive: 通道已恢复")
	}
}

func kaResultFail(err error) {
	kaMu.Lock()
	kaFail++
	n := kaFail
	kaMu.Unlock()
	if n == 1 || n%10 == 0 {
		logBuf.write("keepalive: 探测失败 (%d 次): %v", n, err)
	}
}

