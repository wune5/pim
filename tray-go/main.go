// pim 托盘客户端 (Go 版) —— 接收 pim 容器的消息推送, 系统托盘常驻。
//
// 支持 Windows / macOS / Linux:
//   - 连接服务端 SSE(/notify/events), 实时消息弹系统通知 + 未读角标 + 图标闪烁
//   - backlog(历史消息)只累计未读不弹窗, 与网页端行为一致
//   - 悬浮 tooltip 显示未读消息摘要(QQ 式)
//   - 图标: 绿=在线, 暗灰=断开, 浅灰=暂停, 橙=闪烁高亮相
//
// 配置: 同目录 config.json (首次运行自动生成), 例如:
//
//	{"server": "https://192.168.20.19:3001", "verify_tls": false}
//
// 单文件静态编译, 无运行时依赖(windowsgui 子系统, 双击运行不弹 cmd 窗口):
//	go build -ldflags "-s -w -H windowsgui" -o pim-tray.exe .
package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gen2brain/beeep"
)

// ---------- 配置 ----------

type Config struct {
	Server    string `json:"server"`
	VerifyTLS bool   `json:"verify_tls"`
}

var (
	baseDir   = mustExeDir()
	cfgPath   = filepath.Join(baseDir, "config.json")
	logPath   = filepath.Join(baseDir, "tray.log")
	logMu     sync.Mutex
	cfg       = loadConfig()
	serverURL = strings.TrimRight(cfg.Server, "/")
	eventsURL = serverURL + "/notify/events"
)

func mustExeDir() string {
	exe, err := os.Executable()
	if err != nil {
		exe, _ = filepath.Abs(os.Args[0])
	}
	return filepath.Dir(exe)
}

func loadConfig() Config {
	var c Config
	if _, err := os.Stat(cfgPath); err != nil {
		c = Config{Server: "https://192.168.20.19:3001", VerifyTLS: false}
		b, _ := json.MarshalIndent(c, "", "  ")
		os.WriteFile(cfgPath, b, 0o644)
	}
	b, err := os.ReadFile(cfgPath)
	if err == nil {
		json.Unmarshal(b, &c)
	}
	if c.Server == "" {
		fmt.Fprintln(os.Stderr, "请编辑 config.json 填入服务器地址, 例如 https://192.168.20.19:3001")
		os.Exit(1)
	}
	return c
}

func logf(format string, args ...any) {
	logMu.Lock()
	defer logMu.Unlock()
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

// ---------- 共享状态 ----------

type Message struct {
	App   string `json:"app"`
	Title string `json:"title"`
	Body  string `json:"body"`
	TS    string `json:"ts"`
	NID   uint64 `json:"nid"` // 通知 id(daemon 分配), 点消息行触发"查看"用
	Act   string `json:"act"` // 通知 action key(如 default)
}

type stateT struct {
	mu        sync.Mutex
	connected bool
	paused    bool
	unread    int
	blinkOn   bool
	recent    []Message // 最近消息, 供 tooltip 摘要 (最多 10 条)
}

var st stateT

// HTTP 客户端: 局域网工具不走系统代理; 自签名证书按配置放行
var httpClient = &http.Client{
	Transport: &http.Transport{
		Proxy:          nil, // 强制直连, 不读任何代理配置
		TLSClientConfig: &tls.Config{InsecureSkipVerify: !cfg.VerifyTLS},
	},
}

// ---------- 入口 ----------

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--focus" || os.Args[1] == "--focus2") {
		// 自测: 三级策略找回桌面标签页, 命中退出 0, 未命中退出 2。
		// --focus2 先等 6s 让 focusWorker 预取缓存(模拟常驻托盘热缓存场景)
		if os.Args[1] == "--focus2" {
			time.Sleep(6 * time.Second)
		}
		if testFocus == nil {
			fmt.Println("--focus only supported on windows")
			os.Exit(3)
		}
		if !testFocus() {
			os.Exit(2)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "--test-once" {
		testOnce()
		return
	}
	logf("=== pim-tray (go) start, server=%s ===", cfg.Server)
	uiRun(onReady)
}

func clearUnread() {
	st.mu.Lock()
	st.unread = 0
	st.blinkOn = false
	st.recent = nil // 清除后卡片不应再显示旧消息, 新消息从零开始累积
	st.mu.Unlock()
	// 重绘托盘图标(去角标/停闪烁) + 刷新卡片。
	// 只调 cardRefreshUI 是不够的: 闪烁定时器在未读清零后 need=false 不再重绘,
	// 最后画上去的带角标图标会永久卡在任务栏(点消息行/打开桌面都出现过)
	if uiRefreshHook != nil {
		uiRefreshHook()
	} else {
		cardRefreshUI()
	}
	// 同步服务器: 清掉 relay 历史, 避免重启托盘重连时重放已清除的消息
	go func() {
		t0 := time.Now()
		req, err := http.NewRequest(http.MethodPost, serverURL+"/notify/clear", nil)
		if err != nil {
			logf("clear server ERROR: %v", err)
			return
		}
		c := *httpClient
		c.Timeout = 5 * time.Second
		resp, err := c.Do(req)
		if err != nil {
			logf("clear server ERROR: %v", err)
			return
		}
		resp.Body.Close()
		logf("server history cleared: %d (in %v)", resp.StatusCode, time.Since(t0).Round(time.Millisecond))
	}()
}

// notifyClick 请求 relay 伪造通知的 ActionInvoked 信号(等效点击 QQ 通知里的
// 「查看」按钮), 让 docker 里的 QQ 直接打开该消息对应的聊天窗口。
// 通知过期后客户端可能不再响应, 属预期行为(仅最新消息有效)。
func notifyClick(m Message) {
	if m.NID == 0 {
		return
	}
	body, _ := json.Marshal(map[string]any{"nid": m.NID, "act": m.Act})
	req, err := http.NewRequest(http.MethodPost, serverURL+"/notify/click", bytes.NewReader(body))
	if err != nil {
		logf("click req ERROR: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	c := *httpClient
	c.Timeout = 5 * time.Second
	resp, err := c.Do(req)
	if err != nil {
		logf("click server ERROR: %v", err)
		return
	}
	resp.Body.Close()
	logf("notify click id=%d act=%q -> %d", m.NID, m.Act, resp.StatusCode)
}

// ---------- 消息处理 ----------

func handle(m Message, backlog bool) {
	st.mu.Lock()
	paused := st.paused
	st.recent = append([]Message{m}, st.recent...)
	if len(st.recent) > 10 {
		st.recent = st.recent[:10]
	}
	st.mu.Unlock()

	if backlog {
		// 历史消息: 只累计未读, 不弹窗(与网页端一致)
		if !paused {
			st.mu.Lock()
			st.unread++
			st.mu.Unlock()
		}
	} else if paused {
		logf("realtime msg skipped (paused)")
	} else {
		title := m.Title
		if title == "" {
			title = m.App
		}
		if title == "" {
			title = "新消息"
		}
		go notify(m.App, title, m.Body)
		st.mu.Lock()
		st.unread++
		st.mu.Unlock()
	}
	logf("handled: backlog=%v paused=%v unread=%d", backlog, paused, unreadLocked())
	cardRefreshUI()
}

func unreadLocked() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.unread
}

// ---------- 系统通知 ----------

// notify 弹系统通知; app 作为来源应用名显示(Windows toast 头部/通知中心分组)
var notifyMu sync.Mutex

func notify(app, title, body string) {
	defer func() {
		if r := recover(); r != nil {
			logf("notify PANIC: %v", r)
		}
	}()
	if app == "" {
		app = "pim"
	}
	// beeep.AppName 是全局变量, 并发弹通知时可能串台, 串行化
	notifyMu.Lock()
	defer notifyMu.Unlock()
	beeep.AppName = app
	if err := beeep.Notify(title, body, ""); err != nil {
		logf("notify ERROR: %v", err)
	} else {
		logf("toast OK: [%s] %s | %s", app, title, clip(body, 30))
	}
}

// ---------- SSE ----------

func sseLoop(refreshUI func()) {
	backoff := 2 * time.Second
	logf("sse_loop start -> %s", eventsURL)
	for {
		err := sseOnce(refreshUI)
		st.mu.Lock()
		st.connected = false
		st.mu.Unlock()
		refreshUI()
		if err != nil {
			logf("SSE error: %v; retry in %v", err, backoff)
		}
		time.Sleep(backoff)
		backoff = min(backoff*2, 60*time.Second)
		if err == nil {
			backoff = 2 * time.Second
		}
	}
}

func sseOnce(refreshUI func()) error {
	req, err := http.NewRequest("GET", eventsURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	st.mu.Lock()
	st.connected = true
	st.mu.Unlock()
	logf("SSE connected HTTP %d", resp.StatusCode)
	refreshUI()

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	event := "message"
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			event = "message"
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(line[6:])
		case strings.HasPrefix(line, "data:"):
			var m Message
			if json.Unmarshal([]byte(strings.TrimSpace(line[5:])), &m) == nil {
				logf("event %s: %s %s | %s", event, m.App, m.Title, clip(m.Body, 20))
				handle(m, event == "backlog")
				refreshUI()
			}
		}
	}
	return sc.Err()
}

func testOnce() {
	req, _ := http.NewRequest("GET", eventsURL, nil)
	resp, err := httpClient.Do(req)
	if err != nil {
		fmt.Println("ERROR", err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	fmt.Println("HTTP", resp.StatusCode)
	sc := bufio.NewScanner(resp.Body)
	n, ev := 0, ""
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "event:") {
			ev = strings.TrimSpace(line[6:])
			fmt.Println("EVENT", ev)
			continue
		}
		if strings.HasPrefix(line, "data:") {
			fmt.Println("DATA", clip(strings.TrimSpace(line[5:]), 120))
			if n++; n >= 3 {
				break
			}
		}
	}
}

// ---------- tooltip ----------

func clip(s string, n int) string {
	s = strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:max(n-1, 1)]) + "…"
}

// ---------- 工具 ----------

func openURL(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	_ = cmd.Start()
}

func itoa(n int) string {
	return strconv.Itoa(n)
}
