// yltp v2 - Minecraft 专属低延迟游戏传输协议
// X25519+PSK 握手, ChaCha20-Poly1305, SACK256, 影子双发, XOR-FEC,
// EDT Pacer, 端口跳跃. 服务端只转发本机固定目标, 不是开放代理.
package main

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// version 每次交付递增; 文件名/面板/日志/--version 统一带此版本号.
const version = "v2.2.0"

var pauseOnError bool

func exeDir() string {
	exe, err := os.Executable()
	if err != nil {
		wd, _ := os.Getwd()
		return wd
	}
	return filepath.Dir(exe)
}

func setupLogFile(name string) {
	f, err := os.OpenFile(filepath.Join(exeDir(), name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		log.Printf("警告: 无法写日志文件 %s: %v", name, err)
		return
	}
	log.SetOutput(io.MultiWriter(os.Stdout, f))
}

func fatalf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	log.Printf("错误: %s", msg)
	fmt.Fprintf(os.Stderr, "\n出错了: %s\n", msg)
	if pauseOnError && os.Getenv("YLTP_NO_PAUSE") == "" {
		fmt.Println("按回车键关闭窗口...")
		bufio.NewReader(os.Stdin).ReadString('\n')
	}
	os.Exit(1)
}

func tuneTCP(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		tc.SetNoDelay(true)
		tc.SetKeepAlive(true)
		tc.SetKeepAlivePeriod(30 * time.Second)
		tc.SetReadBuffer(1 << 20)
		tc.SetWriteBuffer(1 << 20)
	}
}

func tuneUDP(u *net.UDPConn) {
	if err := u.SetReadBuffer(8 << 20); err != nil {
		log.Printf("UDP 读缓冲设置失败: %v", err)
	}
	if err := u.SetWriteBuffer(8 << 20); err != nil {
		log.Printf("UDP 写缓冲设置失败: %v", err)
	}
}

// ---------- 服务端 ----------
type serverState struct {
	udp      *net.UDPConn
	target   string
	mu       sync.Mutex
	sessions map[uint64]*session
	hellos   map[uint64][]byte // sid -> 已发 SERVER_HELLO(重传用)
	helloKey map[uint64]string // sid -> client pub 指纹
	replay   *replayCache
	authDrop int64
}

func runServer(listen, target string) error {
	return runServerContext(context.Background(), listen, target, nil)
}

func runServerContext(ctx context.Context, listen, target string, onReady func(net.Addr)) error {
	ua, err := net.ResolveUDPAddr("udp", listen)
	if err != nil {
		return fmt.Errorf("服务端监听地址解析失败 %s: %w", listen, err)
	}
	udp, err := net.ListenUDP("udp", ua)
	if err != nil {
		return fmt.Errorf("服务端 UDP 端口监听失败 %s (可能被占用): %w", listen, err)
	}
	tuneUDP(udp)
	log.Printf("yltp %s server udp %s -> tcp %s", version, udp.LocalAddr(), target)
	srv := &serverState{udp: udp, target: target,
		sessions: map[uint64]*session{}, hellos: map[uint64][]byte{},
		helloKey: map[uint64]string{}, replay: newReplayCache()}
	stopClose := context.AfterFunc(ctx, func() { _ = udp.Close() })
	defer stopClose()
	defer func() {
		_ = udp.Close()
		srv.mu.Lock()
		sessions := make([]*session, 0, len(srv.sessions))
		for _, s := range srv.sessions {
			sessions = append(sessions, s)
		}
		srv.mu.Unlock()
		for _, s := range sessions {
			s.close()
		}
	}()
	if onReady != nil {
		onReady(udp.LocalAddr())
	}
	buf := make([]byte, 65536)
	for {
		n, from, err := udp.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("服务端 UDP 接收失败: %w", err)
		}
		pkt := append([]byte{}, buf[:n]...)
		if len(pkt) == helloLen && pkt[0] == protoVer<<4|pktHello {
			srv.onHello(pkt, from)
			continue
		}
		f, ok := parseHeader(pkt)
		if !ok {
			srv.authDrop++
			continue
		}
		srv.mu.Lock()
		s := srv.sessions[f.sid]
		srv.mu.Unlock()
		if s == nil || s.closed.Load() {
			srv.authDrop++ // 未知会话: 静默丢弃
			continue
		}
		s.onPacket(pkt, from)
	}
}

func (srv *serverState) onHello(pkt []byte, from *net.UDPAddr) {
	h, ok := parseHello(pkt)
	if !ok || h.isServer {
		srv.authDrop++
		return // 验签失败/时间戳过期: 静默丢弃
	}
	pubKey := string(h.pub)
	srv.mu.Lock()
	if existing, ok := srv.hellos[h.sid]; ok && srv.helloKey[h.sid] == pubKey {
		// 同一握手重传: 原样重发 SERVER_HELLO
		srv.mu.Unlock()
		srv.udp.WriteToUDP(existing, from)
		return
	}
	srv.mu.Unlock()
	if !srv.replay.check(pkt) {
		srv.authDrop++
		return // 重放
	}
	curve := ecdh.X25519()
	clientPub, err := curve.NewPublicKey(h.pub)
	if err != nil {
		srv.authDrop++
		return
	}
	priv, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		return
	}
	shared, err := priv.ECDH(clientPub)
	if err != nil {
		srv.authDrop++
		return
	}
	serverNonce := make([]byte, 16)
	rand.Read(serverNonce)
	var eb [4]byte
	rand.Read(eb[:])
	epoch := binary.BigEndian.Uint32(eb[:])
	if epoch == 0 {
		epoch = 1
	}
	keyC2S, keyS2C := deriveKeys(shared, h.nonce, serverNonce, epoch)
	tcp, err := net.DialTimeout("tcp", srv.target, 5*time.Second)
	if err != nil {
		log.Printf("dial target: %v", err)
		return
	}
	tuneTCP(tcp)
	s := newSession(h.sid, epoch, true, keyC2S, keyS2C, srv.udp, from, tcp)
	serverHello := buildHello(true, h.sid, epoch, priv, serverNonce)
	srv.mu.Lock()
	if old := srv.sessions[h.sid]; old != nil && !old.closed.Load() {
		old.close()
	}
	srv.sessions[h.sid] = s
	srv.hellos[h.sid] = serverHello
	srv.helloKey[h.sid] = pubKey
	srv.mu.Unlock()
	s.onClose = func() {
		srv.mu.Lock()
		if srv.sessions[h.sid] == s {
			delete(srv.sessions, h.sid)
			delete(srv.hellos, h.sid)
			delete(srv.helloKey, h.sid)
		}
		srv.mu.Unlock()
	}
	s.start()
	go s.tcpToUdp()
	srv.udp.WriteToUDP(serverHello, from)
	log.Printf("session %d open from %s epoch=%d", h.sid, from, epoch)
}

// ---------- 客户端(本地小转发器) ----------
func runClient(listen, server string) error {
	cfg := defaultConfig()
	host, portStr, err := net.SplitHostPort(listen)
	_ = host
	if err == nil {
		if p, e := strconv.Atoi(portStr); e == nil {
			cfg.ListenPort = p
		}
	}
	if h, _, err := net.SplitHostPort(server); err == nil {
		cfg.ServerHost = h
	}
	ctl := &controller{cfg: cfg, state: "未启动"}
	if err := ctl.start(cfg); err != nil {
		return err
	}
	select {}
}

// dialSession 对一条游戏 TCP 连接做握手并启动会话, 返回 session
func dialSession(tcp net.Conn, server string, cfg clientConfig) (*session, error) {
	tuneTCP(tcp)
	host, _, err := net.SplitHostPort(server)
	if err != nil {
		return nil, fmt.Errorf("服务端地址格式不对 %s", server)
	}
	sa, err := net.ResolveUDPAddr("udp", server)
	if err != nil {
		return nil, fmt.Errorf("服务端地址解析失败 %s (检查网络/DNS): %w", server, err)
	}
	network := "udp6"
	if sa.IP.To4() != nil {
		network = "udp4"
	}
	udp, err := net.ListenUDP(network, nil)
	if err != nil {
		return nil, fmt.Errorf("本地 UDP 创建失败: %w", err)
	}
	tuneUDP(udp)
	var b8 [8]byte
	rand.Read(b8[:])
	sid := binary.BigEndian.Uint64(b8[:])
	curve := ecdh.X25519()
	priv, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		udp.Close()
		return nil, err
	}
	clientNonce := make([]byte, 16)
	rand.Read(clientNonce)
	hello := buildHello(false, sid, 0, priv, clientNonce)
	var sess *session
	buf := make([]byte, 65536)
	deadline := time.Now().Add(15 * time.Second)
	for sess == nil {
		udp.WriteToUDP(hello, sa)
		udp.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, _, err := udp.ReadFromUDP(buf)
		if err != nil {
			if time.Now().After(deadline) {
				udp.Close()
				return nil, fmt.Errorf("握手超时: 连不上服务端 %s (检查网络/密钥是否正确, 或 UDP 被防火墙/代理拦截; 注意 v1 旧版与 v2 不兼容)", server)
			}
			continue
		}
		h, ok := parseHello(buf[:n])
		if !ok || !h.isServer || h.sid != sid {
			continue
		}
		serverPub, err := curve.NewPublicKey(h.pub)
		if err != nil {
			continue
		}
		shared, err := priv.ECDH(serverPub)
		if err != nil {
			continue
		}
		keyC2S, keyS2C := deriveKeys(shared, clientNonce, h.nonce, h.epoch)
		sess = newSession(sid, h.epoch, false, keyC2S, keyS2C, udp, sa, tcp)
	}
	udp.SetReadDeadline(time.Time{})
	sess.hopBase = cfg.PortStart
	sess.hopSpan = cfg.PortEnd - cfg.PortStart + 1
	sess.serverH = host
	if cfg.UpMbps > 0 {
		sess.rateCap = cfg.UpMbps * 1e6 / 8
		sess.rateFloor = sess.rateCap / 2
		sess.rateBps = sess.rateCap
	}
	log.Printf("已连接: 会话 %d 握手成功, 隧道通了 (v2)", sid)
	sess.start()
	go sess.recvLoop(udp)
	return sess, nil
}

func main() {
	timeBeginPeriod1()
	fs := flag.NewFlagSet("yltp", flag.ContinueOnError)
	mode := fs.String("mode", "", "server|client")
	listen := fs.String("listen", "", "server: UDP监听; client: 本地TCP监听")
	server := fs.String("server", "", "client: 服务端 UDP 地址 host:port")
	target := fs.String("target", "127.0.0.1:25565", "server: 转发目标(固定)")
	keyFile := fs.String("key", "", "预共享密钥文件")
	panel := fs.Bool("panel", true, "client: 打开操控面板")
	launcherHelper := fs.Bool("launcher-helper", false, "以 XMCL launcher-managed sidecar 协议运行")
	showVer := fs.Bool("version", false, "打印版本号并退出")
	if err := fs.Parse(os.Args[1:]); err != nil {
		pauseOnError = true
		fatalf("参数错误: %v", err)
	}
	if *showVer {
		fmt.Printf("yltp %s\n", version)
		return
	}
	if *launcherHelper {
		if err := runLauncherHelper(os.Stdin, os.Stdout); err != nil {
			_ = json.NewEncoder(os.Stdout).Encode(launcherEvent{Type: "error", Version: version, Message: err.Error()})
			os.Exit(1)
		}
		return
	}
	if *mode == "" {
		*mode = "client"
		if *server == "" {
			*server = "k7m4q9.wuh30617.dpdns.org:39565"
		}
		if *keyFile == "" {
			*keyFile = "key.txt"
		}
	}
	pauseOnError = *mode == "client"
	if *mode == "client" {
		setupLogFile("yltp-client.log")
	}
	log.Printf("yltp %s (%s)", version, *mode)
	if *keyFile == "" {
		fatalf("没有指定密钥文件 (-key), 请把 key.txt 和 exe 放在同一文件夹")
	}
	keyPath := *keyFile
	if !filepath.IsAbs(keyPath) {
		cand := filepath.Join(exeDir(), keyPath)
		if _, err := os.Stat(cand); err == nil {
			keyPath = cand
		} else if _, err := os.Stat(keyPath); err != nil {
			keyPath = cand
		}
	}
	kb, err := os.ReadFile(keyPath)
	if err != nil || strings.TrimSpace(string(kb)) == "" {
		if *mode != "client" || !*panel {
			fatalf("找不到密钥文件: %s\n请把 key.txt 和 exe 放在同一文件夹再双击运行 (%v)", keyPath, err)
		}
		log.Printf("还没设置密钥, 请在操控面板里填写")
	} else {
		initPSK(strings.TrimSpace(string(kb)))
	}
	switch *mode {
	case "server":
		if *listen == "" {
			*listen = ":39565"
		}
		if err := runServer(*listen, *target); err != nil {
			fatalf("%v", err)
		}
	case "client":
		if *panel {
			cfg := loadConfig()
			if *listen != "" {
				if _, ps, e := net.SplitHostPort(*listen); e == nil {
					if p, e2 := strconv.Atoi(ps); e2 == nil {
						cfg.ListenPort = p
					}
				}
			}
			// 仅当命令行显式给了 -server 才覆盖面板已存的服务器地址,
			// 否则默认值会把用户在面板里改的地址每次启动冲掉.
			serverSet := false
			fs.Visit(func(f *flag.Flag) {
				if f.Name == "server" {
					serverSet = true
				}
			})
			if serverSet && *server != "" {
				if h, _, e := net.SplitHostPort(*server); e == nil {
					cfg.ServerHost = h
				}
			}
			if err := runPanelClient(cfg); err != nil {
				fatalf("%v", err)
			}
			return
		}
		if *listen == "" {
			*listen = "127.0.0.1:25566"
		}
		if *server == "" {
			*server = "k7m4q9.wuh30617.dpdns.org:39565"
		}
		if err := runClient(*listen, *server); err != nil {
			fatalf("%v", err)
		}
	default:
		fatalf("未知模式 %q, 应为 server 或 client", *mode)
	}
}
