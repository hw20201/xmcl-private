// 客户端操控面板: 内嵌本地 Web 面板, 只绑回环, token 防跨站调用.
// 填密钥/选端口/启停转发/看状态. 配置存 yltp-client.json(不含密钥), 密钥存 key.txt.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type clientConfig struct {
	ListenPort int     `json:"listen_port"` // 本地监听端口
	ServerHost string  `json:"server_host"`
	ServerPort int     `json:"server_port"` // 服务端当前入口端口
	PortStart  int     `json:"port_start"`  // 服务端端口范围起
	PortEnd    int     `json:"port_end"`    // 服务端端口范围止
	UpMbps     float64 `json:"up_mbps"`
	DownMbps   float64 `json:"down_mbps"` // 服务端下行上限, 协议不变时仅保存预留
	PanelPort  int     `json:"panel_port"`
}

// 面板端口与转发监听端口强制分离: 面板默认 18080(顺延范围 18080-18129),
// 转发监听默认 25566, 两者永不相同, 顺延时互相避让.
// 旧版面板默认 25567 与转发顺延范围相邻, 曾导致游戏连到面板 HTTP 服务.
const (
	defaultListenPort = 25566
	defaultPanelPort  = 18080
	panelPortRange    = 50 // 面板顺延范围: defaultPanelPort .. defaultPanelPort+49
)

func defaultConfig() clientConfig {
	return clientConfig{ListenPort: defaultListenPort, ServerHost: "k7m4q9.wuh30617.dpdns.org", ServerPort: 39565,
		PortStart: 39500, PortEnd: 39599, UpMbps: 4, DownMbps: 12, PanelPort: defaultPanelPort}
}

// inPanelRange 判断端口是否落在面板顺延范围内
func inPanelRange(port int) bool {
	return port >= defaultPanelPort && port < defaultPanelPort+panelPortRange
}

// sanitizeConfig 纠正已存配置里的端口冲突, 返回纠正说明(无纠正为空)
func sanitizeConfig(cfg clientConfig) (clientConfig, string) {
	var notes []string
	// 先处理监听等于(旧)面板端口: 这正是游戏连到面板的冲突配置
	if cfg.ListenPort == cfg.PanelPort || inPanelRange(cfg.ListenPort) {
		cfg.ListenPort = defaultListenPort
		notes = append(notes, "本地监听端口与面板端口冲突, 已自动纠正为 25566, 游戏地址填 127.0.0.1:25566")
	}
	// 旧版面板端口(25567 附近, 与转发顺延范围相邻)迁移到 18080
	if cfg.PanelPort >= defaultListenPort && cfg.PanelPort < defaultListenPort+panelPortRange {
		cfg.PanelPort = defaultPanelPort
		notes = append(notes, "面板端口已从旧版位置迁移到 18080")
	}
	if cfg.PanelPort < 1 || cfg.PanelPort > 65535 {
		cfg.PanelPort = defaultPanelPort
		notes = append(notes, "面板端口无效, 已重置为 18080")
	}
	return cfg, strings.Join(notes, "; ")
}

func (c *clientConfig) validate() error {
	if c.ListenPort < 1 || c.ListenPort > 65535 {
		return fmt.Errorf("本地监听端口要在 1-65535 之间")
	}
	if c.PanelPort != 0 && c.ListenPort == c.PanelPort {
		return fmt.Errorf("本地监听端口不能和面板端口相同 (面板 %d), 游戏要连转发端口不是面板, 请改回 25566", c.PanelPort)
	}
	if inPanelRange(c.ListenPort) {
		return fmt.Errorf("本地监听端口 %d 落在面板端口范围 18080-18129 内, 会和面板冲突, 请改回 25566", c.ListenPort)
	}
	if strings.TrimSpace(c.ServerHost) == "" {
		return fmt.Errorf("服务器地址不能为空")
	}
	if c.ServerPort < 0 || c.ServerPort > 65535 {
		return fmt.Errorf("服务端入口端口无效")
	}
	if c.PortStart < 1 || c.PortEnd > 65535 || c.PortStart > c.PortEnd {
		return fmt.Errorf("服务器端口范围不对 (起<=止, 1-65535)")
	}
	if c.UpMbps <= 0 || c.UpMbps > 1000 || c.DownMbps <= 0 || c.DownMbps > 1000 {
		return fmt.Errorf("速率要在 0-1000 Mbps 之间")
	}
	return nil
}

func configPath() string { return filepath.Join(exeDir(), "yltp-client.json") }
func keyPathDefault() string {
	return filepath.Join(exeDir(), "key.txt")
}

// configNotice 启动时配置纠正提示, 面板状态区显示
var configNotice string

func loadConfig() clientConfig {
	cfg := defaultConfig()
	if b, err := os.ReadFile(configPath()); err == nil {
		json.Unmarshal(b, &cfg)
	}
	var note string
	cfg, note = sanitizeConfig(cfg)
	if note != "" {
		configNotice = note
		log.Printf("配置已纠正: %s", note)
		saveConfig(cfg) // 写回, 下次不再冲突
	}
	if cfg.validate() != nil {
		return defaultConfig()
	}
	return cfg
}

func saveConfig(cfg clientConfig) error {
	b, _ := json.MarshalIndent(cfg, "", "  ")
	return os.WriteFile(configPath(), b, 0600)
}

func keyIsSet() bool {
	b, err := os.ReadFile(keyPathDefault())
	return err == nil && strings.TrimSpace(string(b)) != ""
}

func saveKey(key string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("密钥不能为空")
	}
	// 0600: Linux/macOS 仅本人可读; Windows 上等效为当前用户文件权限(ACL 以系统为准)
	if err := os.WriteFile(keyPathDefault(), []byte(key+"\n"), 0600); err != nil {
		return fmt.Errorf("保存密钥失败: %w", err)
	}
	initPSK(key)
	return nil
}

// listenReusable 带 SO_REUSEADDR 监听, 绑定失败短重试
func listenReusable(addr string) (net.Listener, error) {
	lc := net.ListenConfig{Control: func(network, address string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) { setReuse(fd) })
	}}
	var err error
	var ln net.Listener
	for i := 0; i < 3; i++ {
		ln, err = lc.Listen(context.Background(), "tcp", addr)
		if err == nil {
			return ln, nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return nil, err
}

// probeOldInstance 判断端口占用者是不是旧 yltp 面板
func probeOldInstance(port int) bool {
	cl := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := cl.Get(fmt.Sprintf("http://127.0.0.1:%d/api/ping", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var v struct {
		App string `json:"app"`
	}
	return json.NewDecoder(resp.Body).Decode(&v) == nil && v.App == "yltp-panel"
}

// takeoverOldInstance 通知旧实例退出(自定义头防网页 CSRF), 等端口释放
func takeoverOldInstance(port int) bool {
	req, _ := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d/api/shutdown-local", port), nil)
	req.Header.Set("X-YLTP-Takeover", "1")
	cl := &http.Client{Timeout: 2 * time.Second}
	resp, err := cl.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	for i := 0; i < 30; i++ {
		ln, err := listenReusable("127.0.0.1:" + strconv.Itoa(port))
		if err == nil {
			ln.Close()
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// ---------- 转发控制器 ----------
type controller struct {
	mu      sync.Mutex
	cfg     clientConfig
	ln      net.Listener
	running bool
	state   string // 未启动/等待游戏连接/握手成功/已停止
	lastErr string
	sess    *session
	onEvent func(launcherEvent)
}

func (ctl *controller) start(cfg clientConfig) error {
	if !keyIsSet() {
		return fmt.Errorf("还没设置密钥, 先在面板里填密钥再开始")
	}
	kb, err := os.ReadFile(keyPathDefault())
	if err != nil {
		return fmt.Errorf("读不到密钥文件 key.txt: %w", err)
	}
	return ctl.startWithKey(cfg, string(kb), true)
}

func (ctl *controller) startWithKey(cfg clientConfig, key string, persist bool) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("还没设置密钥")
	}
	initPSK(key)
	key = ""
	serverPort := cfg.ServerPort
	if serverPort == 0 {
		serverPort = cfg.PortStart + 65
		if cfg.PortStart > 39565 || cfg.PortEnd < 39565 {
			serverPort = cfg.PortStart
		}
	}
	server := net.JoinHostPort(cfg.ServerHost, strconv.Itoa(serverPort))
	if _, err := net.ResolveUDPAddr("udp", server); err != nil {
		return fmt.Errorf("服务端地址解析失败 %s (检查网络/DNS): %w", server, err)
	}
	// 端口被占自动顺延找空闲端口(最多试 50 个), 实际端口记回配置
	var ln net.Listener
	var err error
	origPort := cfg.ListenPort
	for p := cfg.ListenPort; p < cfg.ListenPort+50 && p <= 65535; p++ {
		if p == cfg.PanelPort || inPanelRange(p) {
			continue // 永不顺延到面板端口上, 否则游戏会连到面板 HTTP 服务
		}
		ln, err = listenReusable("127.0.0.1:" + strconv.Itoa(p))
		if err == nil {
			cfg.ListenPort = p
			break
		}
	}
	if ln == nil {
		return fmt.Errorf("本地端口 %d 起连续 50 个都被占用, 监听失败: %w", origPort, err)
	}
	if cfg.ListenPort != origPort {
		log.Printf("本地端口 %d 被占用, 已自动顺延到 %d, 游戏地址填 127.0.0.1:%d", origPort, cfg.ListenPort, cfg.ListenPort)
	}
	ctl.mu.Lock()
	if ctl.running {
		ctl.mu.Unlock()
		ln.Close()
		return fmt.Errorf("转发已经在运行, 先停止再改配置")
	}
	ctl.cfg, ctl.ln, ctl.running = cfg, ln, true
	ctl.state, ctl.lastErr = "等待游戏连接", ""
	ctl.mu.Unlock()
	if persist {
		if err := saveConfig(cfg); err != nil {
			log.Printf("保存客户端配置失败: %v", err)
		}
	}
	log.Printf("转发已启动: 本地 127.0.0.1:%d -> %s (端口范围 %d-%d), 游戏地址填 127.0.0.1:%d",
		cfg.ListenPort, cfg.ServerHost, cfg.PortStart, cfg.PortEnd, cfg.ListenPort)
	go func() {
		for {
			tcp, err := ln.Accept()
			if err != nil {
				return
			}
			go ctl.handleConn(tcp, server)
		}
	}()
	return nil
}

func (ctl *controller) stop() {
	ctl.mu.Lock()
	ln, sess := ctl.ln, ctl.sess
	ctl.ln, ctl.sess, ctl.running = nil, nil, false
	ctl.state = "已停止"
	ctl.mu.Unlock()
	if ln != nil {
		ln.Close()
	}
	if sess != nil {
		sess.close()
	}
	log.Printf("转发已停止")
}

func (ctl *controller) handleConn(tcp net.Conn, server string) {
	ctl.mu.Lock()
	cfg := ctl.cfg
	ctl.mu.Unlock()
	sess, err := dialSession(tcp, server, cfg)
	if err != nil {
		ctl.mu.Lock()
		ctl.lastErr = err.Error()
		if ctl.running {
			ctl.state = "等待游戏连接"
		}
		ctl.mu.Unlock()
		log.Printf("%v", err)
		if ctl.onEvent != nil {
			ctl.onEvent(launcherEvent{Type: "tunnel_error", Message: err.Error()})
		}
		tcp.Close()
		return
	}
	ctl.mu.Lock()
	ctl.sess = sess
	ctl.state = "握手成功, 隧道通了"
	ctl.mu.Unlock()
	if ctl.onEvent != nil {
		ctl.onEvent(launcherEvent{Type: "tunnel_opened"})
	}
	sess.tcpToUdp()
	ctl.mu.Lock()
	if ctl.sess == sess {
		ctl.sess = nil
		if ctl.running {
			ctl.state = "等待游戏连接"
		}
	}
	ctl.mu.Unlock()
	if ctl.onEvent != nil {
		ctl.onEvent(launcherEvent{Type: "tunnel_closed"})
	}
}

type statusJSON struct {
	Version      string       `json:"version"`
	Running      bool         `json:"running"`
	State        string       `json:"state"`
	LastErr      string       `json:"last_err"`
	KeySet       bool         `json:"key_set"`
	Config       clientConfig `json:"config"`
	SRTTms       int64        `json:"srtt_ms"`
	MinRTTms     int64        `json:"min_rtt_ms"`
	ShadowSaved  int64        `json:"shadow_saved"`
	FECRecovered int64        `json:"fec_recovered"`
	FastRetrans  int64        `json:"fast_retrans"`
	RTORetrans   int64        `json:"rto_retrans"`
	RxDupRetrans int64        `json:"rx_dup_retrans"`
	DupShadow    int64        `json:"dup_shadow"`
	PacerMbps    float64      `json:"pacer_mbps"`
	FuseLevel    int          `json:"fuse_level"`
	HopPort      int          `json:"hop_port"`
	Hops         int64        `json:"hops"`
	PanelPort    int          `json:"panel_port"`
	Notice       string       `json:"notice"`
}

func (ctl *controller) status() statusJSON {
	ctl.mu.Lock()
	st := statusJSON{Version: version, Running: ctl.running, State: ctl.state, LastErr: ctl.lastErr,
		KeySet: keyIsSet(), Config: ctl.cfg, PanelPort: ctl.cfg.PanelPort, Notice: configNotice}
	sess := ctl.sess
	ctl.mu.Unlock()
	if sess != nil && !sess.closed.Load() {
		sess.mu.Lock()
		st.SRTTms = sess.srtt.Milliseconds()
		st.MinRTTms = sess.minRTT.Milliseconds()
		st.ShadowSaved = sess.m.shadowSaved
		st.FECRecovered = sess.m.fecRecovered
		st.FastRetrans = sess.m.resentFast
		st.RTORetrans = sess.m.resentRTO
		st.RxDupRetrans = sess.m.rxDupRetrans
		st.DupShadow = sess.m.dupShadow
		st.PacerMbps = sess.rateBps * 8 / 1e6
		st.FuseLevel = sess.fuseLevel
		st.Hops = sess.m.hops
		sess.mu.Unlock()
		sess.muConn.Lock()
		if sess.peer != nil {
			st.HopPort = sess.peer.Port
		}
		sess.muConn.Unlock()
	}
	return st
}

// ---------- Web 面板 ----------
func runPanelClient(cfg clientConfig) error {
	ctl := &controller{cfg: cfg, state: "未启动"}
	tokenB := make([]byte, 16)
	rand.Read(tokenB)
	token := hex.EncodeToString(tokenB)

	type startReq struct {
		Key    string       `json:"key"`
		Config clientConfig `json:"config"`
	}
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("t") != token && r.Header.Get("X-YLTP-Token") != token {
				http.Error(w, "无权访问", http.StatusForbidden)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("/", auth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, panelHTML)
	}))
	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"app":"yltp-panel","version":"v2"}`)
	})
	mux.HandleFunc("/api/shutdown-local", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("X-YLTP-Takeover") != "1" {
			http.Error(w, "无权访问", http.StatusForbidden)
			return
		}
		w.Write([]byte("ok"))
		go func() {
			log.Printf("收到新实例接管通知, 旧实例退出")
			ctl.stop()
			time.Sleep(200 * time.Millisecond)
			os.Exit(0)
		}()
	})
	mux.HandleFunc("/api/restart", auth(func(w http.ResponseWriter, r *http.Request) {
		var req startReq
		json.NewDecoder(r.Body).Decode(&req)
		if strings.TrimSpace(req.Key) != "" {
			if err := saveKey(req.Key); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
		}
		req.Config.PanelPort = cfg.PanelPort
		ctl.stop()
		time.Sleep(300 * time.Millisecond) // 等监听干净释放
		if err := ctl.start(req.Config); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		w.Write([]byte("ok"))
	}))
	mux.HandleFunc("/api/status", auth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ctl.status())
	}))
	mux.HandleFunc("/api/start", auth(func(w http.ResponseWriter, r *http.Request) {
		var req startReq
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "请求格式不对", 400)
			return
		}
		if strings.TrimSpace(req.Key) != "" {
			if err := saveKey(req.Key); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
		}
		req.Config.PanelPort = cfg.PanelPort
		if err := ctl.start(req.Config); err != nil {
			ctl.mu.Lock()
			ctl.lastErr = err.Error()
			ctl.mu.Unlock()
			http.Error(w, err.Error(), 400)
			return
		}
		w.Write([]byte("ok"))
	}))
	mux.HandleFunc("/api/stop", auth(func(w http.ResponseWriter, r *http.Request) {
		ctl.stop()
		w.Write([]byte("ok"))
	}))
	mux.HandleFunc("/api/save", auth(func(w http.ResponseWriter, r *http.Request) {
		var req startReq
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "请求格式不对", 400)
			return
		}
		req.Config.PanelPort = cfg.PanelPort // 先填实际面板端口再校验分离
		if err := req.Config.validate(); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if strings.TrimSpace(req.Key) != "" {
			if err := saveKey(req.Key); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
		}
		if err := saveConfig(req.Config); err != nil {
			http.Error(w, "保存配置失败: "+err.Error(), 500)
			return
		}
		ctl.mu.Lock()
		if !ctl.running {
			ctl.cfg = req.Config
		}
		ctl.mu.Unlock()
		w.Write([]byte("ok"))
	}))

	// 面板端口被占: 是旧 yltp 实例就接管(通知其退出), 不是就顺延
	var ln net.Listener
	var err error
	port := cfg.PanelPort
	for i := 0; i < 50; i++ {
		if port >= cfg.ListenPort && port < cfg.ListenPort+50 {
			port++ // 面板永不落入转发监听顺延范围
			continue
		}
		ln, err = listenReusable("127.0.0.1:" + strconv.Itoa(port))
		if err == nil {
			break
		}
		if probeOldInstance(port) {
			log.Printf("检测到旧 yltp 实例占用面板端口 %d, 正在接管...", port)
			if takeoverOldInstance(port) {
				ln, err = listenReusable("127.0.0.1:" + strconv.Itoa(port))
				if err == nil {
					log.Printf("接管成功, 旧实例已退出")
					break
				}
			}
			log.Printf("接管失败, 面板端口顺延")
		}
		port++
	}
	if err != nil {
		return fmt.Errorf("操控面板端口监听失败: %w", err)
	}
	cfg.PanelPort = port // 实际面板端口, 后续保存校验以此为准
	ctl.mu.Lock()
	ctl.cfg.PanelPort = port
	ctl.mu.Unlock()
	url := fmt.Sprintf("http://127.0.0.1:%d/?t=%s", port, token)
	log.Printf("YLTP v2 操控面板: %s", url)
	log.Printf("面板只在本机打开, 保持本窗口开着不要关; 关窗口转发就停")

	if keyIsSet() {
		if err := ctl.start(cfg); err != nil {
			log.Printf("自动开始转发失败: %v (可在面板里改好再点开始)", err)
			ctl.mu.Lock()
			ctl.lastErr = err.Error()
			ctl.mu.Unlock()
		}
	} else {
		log.Printf("还没设置密钥, 请在面板里填写密钥后点开始")
	}
	if os.Getenv("YLTP_NO_BROWSER") == "" {
		openBrowser(url)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	return srv.Serve(ln)
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	cmd.Start()
}

const panelHTML = `<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8">
<title>YLTP 游戏转发器操控面板 v2.1.2</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,"Microsoft YaHei",sans-serif;background:#14161a;color:#e8e8e8;margin:0;padding:20px}
.card{max-width:560px;margin:0 auto;background:#1e2128;border-radius:14px;padding:22px}
h1{font-size:19px;margin:0 0 4px}.sub{color:#9aa3b2;font-size:13px;margin-bottom:16px}
label{display:block;font-size:13px;color:#9aa3b2;margin:12px 0 4px}
input{width:100%;box-sizing:border-box;background:#14161a;border:1px solid #333a47;border-radius:8px;color:#fff;padding:9px 11px;font-size:15px}
.row{display:flex;gap:12px}.row>div{flex:1}
button{border:0;border-radius:9px;padding:11px 22px;font-size:15px;cursor:pointer;margin-top:18px}
#start{background:#2f9e5f;color:#fff}#stop{background:#3a4152;color:#fff;margin-left:10px}
#state{font-size:16px;margin:16px 0 6px}.err{color:#ff7b72;font-size:14px;white-space:pre-wrap}
.grid{display:grid;grid-template-columns:1fr 1fr;gap:8px 16px;margin-top:14px;font-size:14px}
.grid b{color:#fff;font-weight:600}.grid span{color:#9aa3b2}
.hint{color:#9aa3b2;font-size:12px;margin-top:14px;line-height:1.6}
</style></head><body><div class="card">
<h1>YLTP 游戏转发器 <span id="ver">v2.1.2</span></h1><div class="sub">填好密钥和端口，点开始，游戏地址填本地监听地址</div>
<label>密钥（<span id="keystate">检测中</span>，留空表示不修改）</label>
<input id="key" type="password" placeholder="粘贴密钥" autocomplete="off">
<div class="row"><div><label>本地监听端口</label><input id="listen" type="number"></div>
<div><label>服务器地址</label><input id="host"></div></div>
<div class="row"><div><label>服务器端口范围起</label><input id="pstart" type="number"></div>
<div><label>服务器端口范围止</label><input id="pend" type="number"></div></div>
<div class="row"><div><label>上行速率 Mbps</label><input id="up" type="number" step="0.5"></div>
<div><label>下行速率 Mbps（服务端决定）</label><input id="down" type="number" step="0.5"></div></div>
<button id="start">开始转发</button><button id="stop">停止/释放端口</button><button id="restart">重启转发</button>
<div id="state">状态：-</div><div class="err" id="err"></div><div class="hint" id="notice"></div>
<div class="grid">
<span>延迟 SRTT</span><b id="srtt">-</b>
<span>最低延迟</span><b id="minrtt">-</b>
<span>当前服务器端口</span><b id="hopport">-</b>
<span>端口跳跃次数</span><b id="hops">-</b>
<span>下行影子救回</span><b id="shadow">-</b>
<span>下行 FEC 救回</span><b id="fec">-</b>
<span>收到重复重传</span><b id="dupre">-</b>
<span>影子重复到达</span><b id="dupsh">-</b>
<span>上行速率上限</span><b id="pacer">-</b>
<span>救援熔断</span><b id="fuse">-</b>
<span>快重传</span><b id="fast">-</b>
<span>超时重传</span><b id="rto">-</b>
</div>
<div class="hint">密钥只保存在 exe 同目录 key.txt，不回显、不外发；其他配置保存在 yltp-client.json，下次打开自动带出。改端口/密钥前先点停止。保持黑色窗口开着，关窗口转发就停。</div>
</div><script>
const t=new URLSearchParams(location.search).get('t');
const H={'X-YLTP-Token':t,'Content-Type':'application/json'};
let filled=false;
function cfg(){return{listen_port:+listen.value,server_host:host.value.trim(),port_start:+pstart.value,port_end:+pend.value,up_mbps:+up.value,down_mbps:+down.value,panel_port:0}}
async function post(p,b){const r=await fetch(p,{method:'POST',headers:H,body:JSON.stringify(b||{})});if(!r.ok)throw new Error(await r.text())}
function portOK(){if(window._panelPort&&+listen.value===window._panelPort){err.textContent='本地监听端口不能和面板端口相同，游戏要连转发端口不是面板，请改回 25566';return false}if(+listen.value>=18080&&+listen.value<=18129){err.textContent='本地监听端口落在面板范围 18080-18129 内，请改回 25566';return false}return true}
start.onclick=async()=>{err.textContent='';if(!portOK())return;try{await post('/api/start',{key:key.value,config:cfg()});key.value=''}catch(e){err.textContent=e.message}refresh()};
stop.onclick=async()=>{await post('/api/stop');refresh()};
restart.onclick=async()=>{err.textContent='';if(!portOK())return;try{await post('/api/restart',{key:key.value,config:cfg()});key.value=''}catch(e){err.textContent=e.message}refresh()};
async function refresh(){try{const s=await(await fetch('/api/status',{headers:H})).json();
keystate.textContent=s.key_set?'已设置':'未设置';
if(!filled){listen.value=s.config.listen_port;host.value=s.config.server_host;pstart.value=s.config.port_start;pend.value=s.config.port_end;up.value=s.config.up_mbps;down.value=s.config.down_mbps;filled=true}
ver.textContent=s.version||'';state.textContent='状态：'+s.state+(s.running?'（游戏地址 127.0.0.1:'+s.config.listen_port+'）':'');
err.textContent=s.last_err||'';notice.textContent=s.notice?('提示：'+s.notice):'';window._panelPort=s.panel_port;
srtt.textContent=s.srtt_ms?s.srtt_ms+' ms':'-';minrtt.textContent=s.min_rtt_ms?s.min_rtt_ms+' ms':'-';
hopport.textContent=s.hop_port||'-';hops.textContent=s.hops;shadow.textContent=s.shadow_saved;
fec.textContent=s.fec_recovered;fast.textContent=s.fast_retrans;rto.textContent=s.rto_retrans;dupre.textContent=s.rx_dup_retrans;dupsh.textContent=s.dup_shadow;pacer.textContent=s.pacer_mbps?s.pacer_mbps.toFixed(1)+' Mbps':'-';fuse.textContent=['正常','半开','熔断'][s.fuse_level]||'-';
}catch(e){state.textContent='状态：面板连接断开（窗口可能已关）'}}
refresh();setInterval(refresh,1000);
</script></body></html>`
