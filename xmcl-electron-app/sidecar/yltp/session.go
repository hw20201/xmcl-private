// 会话: 可靠有序流 + 影子双发 + FEC + Pacer(EDT) + 速率控制 + 指标
package main

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
	"net"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// Netty 单 tick 粘包常在 260~550B: 影子阈值提到 512 覆盖之,
	// 避免落进 FEC n=1 孤立包盲区. 随机填充(若启用)仍只对 <=240B.
	smallThresh           = 512
	padThresh             = 240
	shadowPPSUp           = 60 // v2.1.5: 影子 pps 上限再降, 且另受占比令牌约束
	shadowPPSDown         = 45 // v2.1.6: FEC 恢复后影子回调, 仍受占比令牌约束
	maxBurstBytes         = 1500
	maxTCPWriteQueueBytes = 64 << 20
	// v2.1.1: 在途窗口必须小于 SACK256, 否则一个洞让 base 停住后,
	// 窗口外已被接收端收到的包在发送端不被确认, 被 RTO 反复重传成风暴.
	maxUnackedSeg = 192
	maxUnackedByt = 384 << 10
)

type seg struct {
	seq        uint64
	pay        []byte
	small      bool
	inFEC      bool
	sentAt     time.Time // 首次发送
	lastSent   time.Time
	retries    int
	acked      bool
	shadowSent bool
	lastFast   time.Time
	lastFastAt uint64 // 上次快重传时的 ACK base, 基线未推进不重复快重传
	lastTLP    time.Time
	queuedResc bool      // 已有影子/重传副本在发送队列, 禁止重复入队
	nextRetry  time.Time // RTO 下次允许入队时刻(入队即推进, 不等实际发出)
	holeSince  time.Time // 首次被 SACK 证明为空洞的时刻
}

type sendItem struct {
	prio  int // 0控制 1救援 2小帧 3大帧
	build func() *frame
	size  int // 估算包大小(EDT用)
}

type metrics struct {
	sent, resentFast, resentRTO, shadowSent, shadowSaved   int64
	fecSent, fecRecovered, recv, dup, authDrop, hops       int64
	ackSent, suppressed                                    int64
	ackRecv, dupShadow, sealFail, rxDupRetrans, fuseEvents int64
}

type session struct {
	sid      uint64
	epoch    uint32
	isServer bool
	sendKey  []byte
	recvKey  []byte
	sendDir  byte
	recvDir  byte
	tcp      net.Conn
	closed   atomic.Bool
	done     chan struct{}

	// UDP 通道: 客户端可跳端口换 socket, 服务端固定
	muConn  sync.Mutex
	udp     *net.UDPConn
	peer    *net.UDPAddr
	hopBase int // 客户端跳跃端口范围起点, 0=不跳
	hopSpan int // 跳跃范围宽度
	serverH string

	mu          sync.Mutex
	nextPktNum  uint64
	recvWin     pktWindow
	nextSeq     uint64
	unacked     map[uint64]*seg
	unackedByt  int
	recvNext    uint64
	recvBuf     map[uint64][]byte
	delivered   map[uint64][]byte // 最近交付缓存(FEC恢复用)
	delivOrder  []uint64
	fecBuckets  map[string]*fecBucket
	fecGroup    []fecMember
	fecGroupAt  time.Time
	ackPending  int
	ackSince    time.Time
	lastRecv    time.Time
	recvBytes   int64
	recvRateAt  time.Time
	recvRateVal uint32

	srtt, rttvar time.Duration
	minRTT       time.Duration
	minRTTAt     time.Time
	pingSeq      uint64
	pingAt       map[uint64]time.Time
	pingVia      map[uint64]chan struct{}

	// pacer / 速率
	rateBps     float64 // 当前速率上限 B/s
	rateCap     float64
	rateFloor   float64
	nextEDT     time.Time
	lastDegrade time.Time
	goodSince   time.Time
	lastRecover time.Time
	shadowFuse  bool
	fuseSince   time.Time
	shadowTok   float64
	shadowTokAt time.Time
	shadowPPS   float64
	rescueTok   float64 // 影子+快重传+RTO 合计令牌桶
	fecTok      float64 // FEC 独立额度(突发期与快重传抢预算会饿死 parity)
	fecTokAt    time.Time
	rescueTokAt time.Time
	rescuePPS   float64
	rescueFuse  bool // 熔断: 暂停影子与快重传/TLP, 只留限速 RTO
	fuseLevel   int  // 0正常 1半开(25%救援预算) 2全熔断
	fuseGoodAt  time.Time
	fuseStartAt time.Time
	fuseHalfAt  time.Time
	maxAckBase  uint64
	lastAckSent time.Time
	lossRate    float64
	snapSent    int64
	snapResent  int64
	snapRescue  int64
	snapAt      time.Time
	winData     [5]int64 // v2.1.5: 5s 滑动窗口(每秒一桶)算救援占比
	winRescue   [5]int64
	winIdx      int

	queue chan sendItem
	// TCP 写队列限制 64MiB(不含 tcpWriter 当前正在写的合并缓冲),
	// 收包路径不因游戏读取暂慢而直接停读 UDP.
	writeMu         sync.Mutex
	writeCond       *sync.Cond
	writeQueue      [][]byte
	writeBytes      int
	writeQueueLimit int
	m               metrics
	onClose         func()
}

func newSession(sid uint64, epoch uint32, isServer bool, keyC2S, keyS2C []byte, udp *net.UDPConn, peer *net.UDPAddr, tcp net.Conn) *session {
	s := &session{
		sid: sid, epoch: epoch, isServer: isServer, udp: udp, peer: peer, tcp: tcp,
		done: make(chan struct{}), unacked: map[uint64]*seg{}, recvBuf: map[uint64][]byte{},
		delivered: map[uint64][]byte{}, fecBuckets: map[string]*fecBucket{},
		pingAt: map[uint64]time.Time{}, pingVia: map[uint64]chan struct{}{},
		lastRecv: time.Now(), queue: make(chan sendItem, 4096),
		writeQueueLimit: maxTCPWriteQueueBytes,
		shadowTokAt:     time.Now(), rescueTokAt: time.Now(), fecTokAt: time.Now(), snapAt: time.Now(),
	}
	s.writeCond = sync.NewCond(&s.writeMu)
	if isServer {
		s.sendKey, s.recvKey, s.sendDir, s.recvDir = keyS2C, keyC2S, dirS2C, dirC2S
		s.rateCap, s.rateFloor = 12e6/8, 6e6/8 // v2.1.5: 下限抬高, 不长期贴 4Mbps
		s.shadowPPS = shadowPPSDown
		s.rescuePPS = 25 // v2.1.5: 仅作时间保底 refill; 主预算按数据量挣令牌(见 enqueueSeg)
	} else {
		s.sendKey, s.recvKey, s.sendDir, s.recvDir = keyC2S, keyS2C, dirC2S, dirS2C
		s.rateCap, s.rateFloor = 4e6/8, 2e6/8
		s.shadowPPS = shadowPPSUp
		s.rescuePPS = 15
	}
	s.shadowTok = 6
	s.rescueTok = 20
	s.fecTok = 10
	s.rateBps = s.rateCap
	return s
}

func (s *session) start() {
	go s.tcpWriter()
	go s.senderLoop()
	go s.ticker()
	go s.metricsLoop()
	if !s.isServer && s.hopBase > 0 {
		go s.hopLoop()
	}
}

// writeFull completes a stream write even when a Conn reports a short write
// without an error. A writer that makes no progress is treated as failed so the
// caller cannot spin forever while holding the session's delivery path.
func writeFull(conn net.Conn, data []byte) error {
	for len(data) > 0 {
		n, err := conn.Write(data)
		if n < 0 || n > len(data) {
			return io.ErrShortWrite
		}
		if n > 0 {
			data = data[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// tcpWriter 独占 TCP 写: onData 只入队, ACK 生成不被 MC 客户端读速拖住.
func (s *session) tcpWriter() {
	for {
		s.writeMu.Lock()
		for len(s.writeQueue) == 0 && !s.closed.Load() {
			s.writeCond.Wait()
		}
		if s.closed.Load() {
			s.writeMu.Unlock()
			return
		}
		// Detach the queued slices under the lock, then merge outside it so a
		// large batch cannot hold writeMu while receive paths admit new bytes.
		queue := s.writeQueue
		s.writeQueue = nil
		s.writeBytes = 0
		s.writeCond.Broadcast()
		s.writeMu.Unlock()

		var buf []byte
		for _, b := range queue {
			buf = append(buf, b...)
		}
		if err := writeFull(s.tcp, buf); err != nil {
			s.close()
			return
		}
	}
}

func (s *session) queueWrite(out [][]byte) bool {
	if len(out) == 0 {
		return true
	}
	limit := s.writeQueueLimit
	if limit <= 0 {
		return false
	}
	total := 0
	for _, data := range out {
		if len(data) > limit-total {
			return false
		}
		total += len(data)
	}
	if total == 0 {
		return true
	}

	// Admission is atomic: callers either queue the whole ordered batch or
	// reject it. Never block the shared UDP receive loop on a slow TCP peer.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed.Load() || s.writeBytes < 0 || s.writeBytes > limit || total > limit-s.writeBytes {
		return false
	}
	for _, data := range out {
		if len(data) > 0 {
			s.writeQueue = append(s.writeQueue, data)
		}
	}
	s.writeBytes += total
	s.writeCond.Broadcast()
	return true
}

// ---- 发送通道 ----
// enqueue: 控制/救援包绝不阻塞接收与定时器路径(旧版队列满时 onAck/ticker
// 被堵住, ACK 不再被处理, 进一步放大重传); 队列满直接丢弃, 由后续机制兜底.
// 数据包保持阻塞以对 TCP 形成背压.
func (s *session) enqueue(prio int, size int, build func() *frame) bool {
	if s.closed.Load() {
		return false
	}
	if prio <= 1 {
		select {
		case s.queue <- sendItem{prio: prio, size: size, build: build}:
			return true
		default:
			s.mu.Lock()
			s.m.suppressed++
			s.mu.Unlock()
			return false
		}
	}
	select {
	case s.queue <- sendItem{prio: prio, size: size, build: build}:
		return true
	case <-s.done:
		return false
	}
}

// consumeRescueLocked: 救援总预算令牌桶. allowFuse=true 仅 RTO 兜底可用.
func (s *session) consumeRescueLocked(now time.Time, allowFuse bool) bool {
	scale := 1.0
	if s.fuseLevel == 1 {
		scale = 0.35 // v2.1.5 半开渐进放量(阶梯第一级)
	}
	s.rescueTok += now.Sub(s.rescueTokAt).Seconds() * s.rescuePPS * scale
	if cap := 40.0; s.rescueTok > cap { // v2.1.5: 突发上限收紧, 防积压令牌倾泻
		s.rescueTok = cap
	}
	s.rescueTokAt = now
	if s.fuseLevel == 2 && !allowFuse {
		return false
	}
	if s.rescueTok < 1 {
		return false
	}
	s.rescueTok--
	return true
}

// senderLoop: 四级优先级队列 + EDT 虚拟发包时间.
// v2.1.1: 救援包(prio1)同样走 Pacer, 旧版免限速是风暴放大器.
func (s *session) senderLoop() {
	var pending [4][]sendItem
	empty := func() bool {
		for i := range pending {
			if len(pending[i]) > 0 {
				return false
			}
		}
		return true
	}
	for {
		if empty() {
			select {
			case it := <-s.queue:
				pending[it.prio] = append(pending[it.prio], it)
			case <-s.done:
				return
			}
		}
	drain:
		for {
			select {
			case it := <-s.queue:
				pending[it.prio] = append(pending[it.prio], it)
			default:
				break drain
			}
		}
		var it sendItem
		for i := range pending {
			if len(pending[i]) > 0 {
				it = pending[i][0]
				pending[i] = pending[i][1:]
				break
			}
		}
		if it.prio >= 1 {
			s.mu.Lock()
			now := time.Now()
			// v2.1.4: L1救援受1.25x Pacer+3KB突发上限, 数据1.5KB;
			// 救援插队但不背靠背倾泻触发运营商尾丢.
			rate := s.rateBps
			burst := float64(maxBurstBytes)
			if it.prio == 1 {
				rate *= 1.25 // 救援仍计入 EDT 排队, 仅 1.25x 弹性(全额计入实测 RTO 回升)
				burst = 3000
			}
			lag := time.Duration(burst / rate * float64(time.Second))
			if earliest := now.Add(-lag); s.nextEDT.Before(earliest) {
				s.nextEDT = earliest
			}
			wait := time.Until(s.nextEDT)
			gap := time.Duration(float64(it.size) / rate * float64(time.Second))
			s.nextEDT = s.nextEDT.Add(gap)
			s.mu.Unlock()
			// EDT 睡眠期间若有 prio0(ACK/PING)入队, 立即先发它,
			// 不能让 ACK 被数据 Pacer 的睡眠挡住(实测 ACK 迟到主因之一).
			for wait > 0 {
				step := wait
				if step > 2*time.Millisecond {
					step = 2 * time.Millisecond
				}
				select {
				case <-time.After(step):
				case <-s.done:
					return
				}
				wait -= step
			drainAck:
				for {
					select {
					case qit := <-s.queue:
						if qit.prio == 0 {
							s.transmit(qit.build())
						} else {
							pending[qit.prio] = append(pending[qit.prio], qit)
						}
					default:
						break drainAck
					}
				}
			}
		}
		s.transmit(it.build())
	}
}

func (s *session) transmit(f *frame) {
	if f == nil || s.closed.Load() {
		return
	}
	s.mu.Lock()
	f.sid, f.epoch = s.sid, s.epoch
	f.pktNum = s.nextPktNum
	s.nextPktNum++
	s.mu.Unlock()
	pkt, err := sealFrame(s.sendKey, s.sendDir, f)
	if err != nil {
		// 超长帧静默丢弃曾让 FEC parity+捎带ACK 整包消失且 ACK 被消费
		s.mu.Lock()
		s.m.sealFail++
		s.mu.Unlock()
		if os.Getenv("YLTP_DEBUG") != "" {
			log.Printf("seal err: %v", err)
		}
		return
	}
	s.muConn.Lock()
	udp, peer := s.udp, s.peer
	s.muConn.Unlock()
	if udp == nil || peer == nil {
		return
	}
	udp.WriteToUDP(pkt, peer)
}

// transmitVia 指定 socket/peer 发送(端口跳跃确认用)
func (s *session) transmitVia(f *frame, udp *net.UDPConn, peer *net.UDPAddr) {
	s.mu.Lock()
	f.sid, f.epoch = s.sid, s.epoch
	f.pktNum = s.nextPktNum
	s.nextPktNum++
	s.mu.Unlock()
	pkt, err := sealFrame(s.sendKey, s.sendDir, f)
	if err != nil {
		return
	}
	udp.WriteToUDP(pkt, peer)
}

// 当前 ACK 块; consume=true 时清掉待发计数(捎带/独立ACK发出时)
func (s *session) ackBlockLocked(consume bool) *ackBlock {
	a := &ackBlock{base: s.recvNext, recvRate: s.recvRateVal}
	if s.ackPending > 0 {
		d := time.Since(s.ackSince).Milliseconds()
		if d > 65535 {
			d = 65535
		}
		a.delayMs = uint16(d)
	}
	for seq := range s.recvBuf {
		if seq > s.recvNext && seq < s.recvNext+256 {
			a.set(seq)
		}
	}
	if consume {
		s.ackPending = 0
	}
	return a
}

func (s *session) sendAckNow() {
	// 纯 ACK 限频 1ms: 乱序时旧版每包一 ACK, ACK 本身挤占上行并
	// 反复触发对端快重传扫描. 被限频时 ackPending 保留, ticker 会补发.
	s.mu.Lock()
	now := time.Now()
	if now.Sub(s.lastAckSent) < 1*time.Millisecond {
		s.mu.Unlock()
		return
	}
	s.lastAckSent = now
	s.m.ackSent++
	s.mu.Unlock()
	s.enqueue(0, hdrLen+ackBlkLen+tagLen, func() *frame {
		s.mu.Lock()
		a := s.ackBlockLocked(true)
		s.mu.Unlock()
		return &frame{typ: pktAck, body: a.encode()}
	})
}

// maybePiggyAck 在数据帧 body 前捎带 ACK(有待发时)
func (s *session) dataFrame(typ byte, flags byte, payload []byte) *frame {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ackPending > 0 && hdrLen+ackBlkLen+len(payload)+tagLen <= maxUDPPkt {
		a := s.ackBlockLocked(true)
		body := append(a.encode(), payload...)
		return &frame{typ: typ, flags: flags | flagAckPiggy, body: body}
	}
	// FEC parity 等大帧捎带 ACK 会超 1220 上限整包被 seal 丢弃:
	// 不捎带, ackPending 保留由独立 ACK/ticker 补发.
	return &frame{typ: typ, flags: flags, body: payload}
}

// ---- TCP -> UDP ----
func (s *session) tcpToUdp() {
	buf := make([]byte, 64*1024)
	for {
		n, err := s.tcp.Read(buf)
		// 小读微聚合(<=2ms, 上限 512B): Netty 每 tick 的多次小 flush
		// 合成一帧, 减少帧数/影子数. 大读不等待.
		if err == nil && n > 0 && n < smallThresh {
			s.tcp.SetReadDeadline(time.Now().Add(2 * time.Millisecond))
			for n < smallThresh {
				m, e := s.tcp.Read(buf[n:smallThresh])
				if m > 0 {
					n += m
				}
				if e != nil {
					break
				}
			}
			s.tcp.SetReadDeadline(time.Time{})
		}
		if n > 0 {
			data := append([]byte{}, buf[:n]...)
			small := n <= smallThresh
			for len(data) > 0 {
				m := maxPayload
				if len(data) < m {
					m = len(data)
				}
				s.enqueueSeg(data[:m], small && m == n)
				data = data[m:]
			}
		}
		if err != nil {
			s.enqueue(0, hdrLen+tagLen, func() *frame { return &frame{typ: pktClose} })
			time.Sleep(50 * time.Millisecond)
			s.close()
			return
		}
	}
}

func (s *session) enqueueSeg(pay []byte, small bool) {
	for {
		s.mu.Lock()
		// 流控窗口: 新帧 seq 不得超出 ACK base+240(SACK256 内).
		// 旧版只限 unacked 个数, 空洞卡住 base 时 SACK 删除已收帧后
		// 发送端继续发到 base+256 之外, 那些帧接收端已收到却无法 SACK,
		// 被 RTO 当丢失反复重传(现场 44% RTO 主因之一).
		if len(s.unacked) < maxUnackedSeg && s.unackedByt < maxUnackedByt &&
			s.nextSeq < s.maxAckBase+240 {
			sg := &seg{seq: s.nextSeq, pay: append([]byte{}, pay...), small: small}
			s.nextSeq++
			s.unacked[sg.seq] = sg
			s.unackedByt += len(pay)
			s.m.sent++
			// v2.1.6 救援统一占比预算: 令牌按数据帧挣, 不是固定 pps.
			// 合计约 0.75/数据帧; 影子子预算 0.18, FEC 0.34
			// (小帧弹性分组常为 2~3+1, 0.20/帧不够 parity 停发).
			if s.rescueTok < 40 {
				s.rescueTok += 0.75
			}
			if s.shadowTok < 16 {
				s.shadowTok += 0.35
			}
			if s.fecTok < 24 {
				s.fecTok += 0.34
			}
			s.mu.Unlock()
			s.sendSeg(sg, false, false)
			// v2.1.6: 所有帧进 FEC 分组, 小帧另加影子.
			// 旧版小帧只走影子不进 FEC, 稳态 tick 小帧(260~550B)
			// 场景 FEC 完全停发, 空洞只能等快重传, 批次到达.
			s.fecAdd(sg)
			if small {
				s.scheduleShadow(sg)
			}
			return
		}
		s.mu.Unlock()
		if s.closed.Load() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// sendSeg: 救援副本(影子/重传)同一时刻只允许一份在队列中,
// 旧版 RTO 每 2ms 对同一段重复入队是风暴主因之一.
func (s *session) sendSeg(sg *seg, isShadow, isRetrans bool) bool {
	prio := 3
	if sg.small {
		prio = 2
	}
	rescue := isShadow || isRetrans
	if rescue {
		prio = 1
		s.mu.Lock()
		if sg.acked || sg.queuedResc {
			s.m.suppressed++
			s.mu.Unlock()
			return false
		}
		sg.queuedResc = true
		s.mu.Unlock()
	}
	body := make([]byte, 8+len(sg.pay))
	binary.BigEndian.PutUint64(body, sg.seq)
	copy(body[8:], sg.pay)
	var flags byte
	if isShadow {
		flags |= flagShadow
	}
	ok := s.enqueue(prio, hdrLen+len(body)+tagLen, func() *frame {
		now := time.Now()
		s.mu.Lock()
		if sg.sentAt.IsZero() {
			sg.sentAt = now
		}
		sg.lastSent = now
		if rescue {
			sg.queuedResc = false
		}
		s.mu.Unlock()
		return s.dataFrame(pktData, flags, body)
	})
	if !ok && rescue {
		s.mu.Lock()
		sg.queuedResc = false
		s.mu.Unlock()
	}
	return ok
}

// shadowDelayFor: spread scales with path RTT, clamp(srtt/5, 4ms, 25ms).
// Measured 20ms downstream outages: a 25ms copy cut the max delivery gap from
// ~102ms to ~76ms (p99 118ms->93ms) at ~130ms RTT; 4-8ms copies landed inside
// the outage. Long outages (~120ms) recovered ~16ms slower, so the delay is
// capped at 25ms and still falls back to 4ms on low-RTT paths.
func shadowDelayFor(srtt time.Duration) time.Duration {
	d := srtt / 5
	if d < 4*time.Millisecond {
		d = 4 * time.Millisecond
	}
	if d > 25*time.Millisecond {
		d = 25 * time.Millisecond
	}
	return d
}

func (s *session) shadowDelayLocked() time.Duration { return shadowDelayFor(s.srtt) }

func (s *session) shadowDelay() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shadowDelayLocked()
}

func (s *session) scheduleShadow(sg *seg) {
	delay := s.shadowDelay()
	go func() {
		select {
		case <-time.After(delay):
		case <-s.done:
			return
		}
		// 原包还在 Pacer 队列里没发时影子先跳队只会制造 dup, 等原包发出再计延迟.
		for i := 0; i < 50; i++ {
			s.mu.Lock()
			sent := !sg.lastSent.IsZero() || sg.acked
			s.mu.Unlock()
			if sent {
				break
			}
			select {
			case <-time.After(2 * time.Millisecond):
			case <-s.done:
				return
			}
		}
		s.mu.Lock()
		// 熔断与令牌桶(下行120pps/上行120pps)
		now := time.Now()
		// 时间保底 refill 仅 5pps, 主额度靠数据挣(占比<=~12%);
		// pps 硬上限 shadowPPS 由令牌速率近似保证.
		s.shadowTok += now.Sub(s.shadowTokAt).Seconds() * 5
		if s.shadowTok > 16 {
			s.shadowTok = 16
		}
		s.shadowTokAt = now
		cost := 1.0
		if len(sg.pay) > 320 {
			cost = 2 // 大小帧影子更贵, 优先保真正小帧
		}
		ok := !sg.acked && !sg.queuedResc && !s.shadowFuse && s.fuseLevel == 0 &&
			sg.retries == 0 && s.shadowTok >= cost && !s.closed.Load() &&
			s.consumeRescueLocked(now, false)
		if ok {
			s.shadowTok -= cost
			sg.shadowSent = true
		}
		s.mu.Unlock()
		if ok && s.sendSeg(sg, true, false) {
			s.mu.Lock()
			s.m.shadowSent++
			s.mu.Unlock()
		}
	}()
}

func (s *session) fecAdd(sg *seg) {
	s.mu.Lock()
	if len(s.fecGroup) == 0 {
		s.fecGroupAt = time.Now()
	}
	sg.inFEC = true
	s.fecGroup = append(s.fecGroup, fecMember{seq: sg.seq, pay: sg.pay})
	full := len(s.fecGroup) >= 4
	s.mu.Unlock()
	if full {
		s.fecFlush()
	}
}

// fecFlushDueLocked is called with s.mu held.
func (s *session) fecFlushDueLocked(now time.Time) bool {
	if len(s.fecGroup) == 0 {
		return false
	}
	wait := 15 * time.Millisecond
	// Only parity waits: original DATA and its initial shadow remain immediate.
	// Give a lone small update one 50ms tick to acquire a second member.
	if len(s.fecGroup) == 1 && len(s.fecGroup[0].pay) <= smallThresh {
		wait = 60 * time.Millisecond
	}
	return now.Sub(s.fecGroupAt) >= wait
}

func (s *session) fecFlush() {
	s.mu.Lock()
	group := s.fecGroup
	s.fecGroup = nil
	s.mu.Unlock()
	if len(group) == 0 {
		return
	}
	if len(group) == 1 {
		// 孤立大包无 FEC 保护: 无条件补发影子副本(取消丢包率前提,
		// 否则低丢包率时单包丢失只能等重传, 正是小幅前冲来源)
		s.mu.Lock()
		sg := s.unacked[group[0].seq]
		s.mu.Unlock()
		if sg != nil {
			s.scheduleShadow(sg)
		}
		return
	}
	parity := fecParity(group)
	body := encodeFECBody(group, parity)
	s.mu.Lock()
	// v2.1.4: FEC 独立额度150pps(计入熔断占比), 全熔断期停发;
	// 与快重传共享100pps曾在登录突发饿死parity致RTO回升15%.
	now := time.Now()
	s.fecTok += now.Sub(s.fecTokAt).Seconds() * 12 // 保底 12pps, 主额度按数据挣(0.34/帧)
	if s.fecTok > 24 {
		s.fecTok = 24
	}
	s.fecTokAt = now
	// v2.1.6: flush 到期必发, 令牌不足允许借支到 -6 后续帧偿还;
	// 旧版令牌<1 直接丢弃 parity, 稳态小帧下 FEC 长期停发.
	if s.fecTok < -6 {
		s.m.suppressed++
		s.mu.Unlock()
		return
	}
	s.fecTok--
	s.m.fecSent++
	s.mu.Unlock()
	s.enqueue(1, hdrLen+len(body)+tagLen, func() *frame {
		return s.dataFrame(pktFEC, 0, body)
	})
}

// ---- 接收 ----
func (s *session) onPacket(pkt []byte, from *net.UDPAddr) {
	f, ok := parseHeader(pkt)
	if !ok || f.sid != s.sid || f.epoch != s.epoch {
		atomic.AddInt64(&s.m.authDrop, 1)
		return
	}
	if !openWithKey(s.recvKey, s.recvDir, pkt, f) {
		atomic.AddInt64(&s.m.authDrop, 1)
		return
	}
	s.mu.Lock()
	if !s.recvWin.checkAndMark(f.pktNum) {
		s.mu.Unlock()
		return // 重放/重复包
	}
	s.lastRecv = time.Now()
	s.mu.Unlock()
	if s.isServer {
		// AEAD+抗重放通过后才更新 remoteAddr
		s.muConn.Lock()
		s.peer = from
		s.muConn.Unlock()
	}
	body := f.body
	if f.flags&flagAckPiggy != 0 && len(body) >= ackBlkLen {
		if a, ok := decodeAck(body[:ackBlkLen]); ok {
			s.onAck(a)
		}
		body = body[ackBlkLen:]
	}
	switch f.typ {
	case pktData:
		if len(body) < 8 {
			return
		}
		seq := binary.BigEndian.Uint64(body)
		s.onData(seq, body[8:], f.flags&flagShadow != 0)
	case pktAck:
		if a, ok := decodeAck(body); ok {
			s.onAck(a)
		}
	case pktFEC:
		if seqs, parity, ok := decodeFECBody(body); ok {
			s.onFEC(seqs, parity)
		}
	case pktPing:
		if len(body) >= 8 {
			seq := binary.BigEndian.Uint64(body)
			s.enqueue(0, hdrLen+8+tagLen, func() *frame {
				b := make([]byte, 8)
				binary.BigEndian.PutUint64(b, seq)
				return &frame{typ: pktPong, body: b}
			})
		}
	case pktPong:
		if len(body) >= 8 {
			seq := binary.BigEndian.Uint64(body)
			s.mu.Lock()
			if t, ok := s.pingAt[seq]; ok {
				delete(s.pingAt, seq)
				s.sampleRTTLocked(time.Since(t))
			}
			if ch, ok := s.pingVia[seq]; ok {
				delete(s.pingVia, seq)
				close(ch)
			}
			s.mu.Unlock()
		}
	case pktClose:
		s.close()
	}
}

func (s *session) onData(seq uint64, pay []byte, isShadow bool) {
	s.mu.Lock()
	s.m.recv++
	s.recvBytes += int64(len(pay))
	if seq < s.recvNext {
		s.m.dup++
		if isShadow {
			s.m.dupShadow++
		} else {
			s.m.rxDupRetrans++
		}
		s.mu.Unlock()
		s.sendAckNow() // 重复包说明对端没收到 ACK, 必须立即补 ACK, 否则 RTO 循环
		return
	}
	if _, exists := s.recvBuf[seq]; exists {
		s.m.dup++
		if isShadow {
			s.m.dupShadow++
		} else {
			s.m.rxDupRetrans++
		}
		s.mu.Unlock()
		s.sendAckNow()
		return
	}
	if isShadow {
		s.m.shadowSaved++ // 影子副本先到并填补(原包丢失或迟到)
	}
	s.recvBuf[seq] = append([]byte{}, pay...)
	out := s.drainLocked()
	// ACK 策略: 乱序立即发; 否则攒2包或2ms(ticker)
	ooo := seq != s.recvNext && len(out) == 0
	if s.ackPending == 0 {
		s.ackSince = time.Now()
	}
	s.ackPending++
	needAck := ooo || s.ackPending >= 2
	// Keep the receive order and TCP-queue admission order under the same
	// session lock; port hopping can temporarily run two recvLoop goroutines.
	queued := s.queueWrite(out)
	if !queued {
		closing := s.beginClose()
		s.mu.Unlock()
		if closing {
			log.Printf("session %d TCP delivery queue limit exceeded; closing session", s.sid)
			s.finishClose()
		}
		return
	}
	s.mu.Unlock()
	if needAck {
		s.sendAckNow()
	}
	// FEC 桶可能因此可恢复
	s.tryFECBuckets()
}

// drainLocked 按序交付, 返回待写 TCP 的块
func (s *session) drainLocked() [][]byte {
	var out [][]byte
	for {
		p, ok := s.recvBuf[s.recvNext]
		if !ok {
			break
		}
		delete(s.recvBuf, s.recvNext)
		s.delivered[s.recvNext] = p
		s.delivOrder = append(s.delivOrder, s.recvNext)
		if len(s.delivOrder) > 512 {
			delete(s.delivered, s.delivOrder[0])
			s.delivOrder = s.delivOrder[1:]
		}
		s.recvNext++
		out = append(out, p)
	}
	return out
}

func (s *session) onFEC(seqs []uint64, parity []byte) {
	s.mu.Lock()
	key := fecKey(seqs)
	if len(s.fecBuckets) >= 256 {
		// 清最旧
		var oldK string
		var oldT time.Time
		for k, b := range s.fecBuckets {
			if oldK == "" || b.created.Before(oldT) {
				oldK, oldT = k, b.created
			}
		}
		delete(s.fecBuckets, oldK)
	}
	s.fecBuckets[key] = &fecBucket{seqs: seqs, parity: append([]byte{}, parity...), created: time.Now()}
	s.mu.Unlock()
	s.tryFECBuckets()
}

func (s *session) tryFECBuckets() {
	for {
		s.mu.Lock()
		progress := false
		for key, b := range s.fecBuckets {
			var known []fecMember
			missing := 0
			for _, seq := range b.seqs {
				if p, ok := s.recvBuf[seq]; ok {
					known = append(known, fecMember{seq, p})
				} else if p, ok := s.delivered[seq]; ok {
					known = append(known, fecMember{seq, p})
				} else if seq < s.recvNext {
					// 已交付但缓存已淘汰: 视为已知但拿不到内容, 放弃该桶
					missing = 99
					break
				} else {
					missing++
				}
			}
			if missing == 0 || missing > 1 {
				if missing == 0 || missing == 99 {
					delete(s.fecBuckets, key)
				}
				continue
			}
			rec, ok := fecRecover(b.parity, known)
			delete(s.fecBuckets, key)
			if !ok {
				continue
			}
			// 校验恢复出的 seq 在组内且确实缺失
			valid := false
			for _, seq := range b.seqs {
				if seq == rec.seq {
					valid = true
				}
			}
			if !valid || rec.seq < s.recvNext {
				continue
			}
			if _, exists := s.recvBuf[rec.seq]; exists {
				continue
			}
			s.m.fecRecovered++
			s.recvBuf[rec.seq] = rec.pay
			out := s.drainLocked()
			if s.ackPending == 0 {
				s.ackSince = time.Now()
			}
			s.ackPending++
			queued := s.queueWrite(out)
			if !queued {
				closing := s.beginClose()
				s.mu.Unlock()
				if closing {
					log.Printf("session %d TCP delivery queue limit exceeded during FEC recovery; closing session", s.sid)
					s.finishClose()
				}
				return
			}
			s.mu.Unlock()
			s.sendAckNow()
			progress = true
			break
		}
		if !progress {
			s.mu.Unlock()
			return
		}
	}
}

func (s *session) sampleRTTLocked(r time.Duration) {
	if r <= 0 {
		return
	}
	now := time.Now()
	if s.minRTT == 0 || r < s.minRTT || now.Sub(s.minRTTAt) > 10*time.Minute {
		s.minRTT, s.minRTTAt = r, now
	}
	if s.srtt == 0 {
		s.srtt, s.rttvar = r, r/2
	} else {
		d := s.srtt - r
		if d < 0 {
			d = -d
		}
		s.rttvar = 3*s.rttvar/4 + d/4
		s.srtt = 7*s.srtt/8 + r/8
	}
}

func (s *session) rtoLocked() time.Duration {
	// v2.1.2: 实测 RTT 134ms 时旧 RTO 下限 160ms 余量仅 26ms,
	// ACK 只要稍迟到就误报 RTO(占比 45%, dup 证明原包早已到达).
	// 下限提到 280ms 且至少 srtt+60ms, 真丢包由影子/FEC/快重传先救.
	rto := s.srtt + maxDur(60*time.Millisecond, 4*s.rttvar)
	if s.srtt == 0 {
		rto = 500 * time.Millisecond
	}
	if rto < 280*time.Millisecond {
		rto = 280 * time.Millisecond
	}
	if rto > 1000*time.Millisecond {
		rto = 1000 * time.Millisecond
	}
	return rto
}

func maxDur(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

// fastRetransDue: v2.1.1 关闭单包乱序触发(实测误重传洪泛),
// 统一要求 higher>=2 且空洞已被持续证明 holeAge 达标.
func fastRetransDue(higher int, holeAge, wait time.Duration, small bool) bool {
	// v2.1.4: 大帧有FEC兜底要求higher>=3, 小帧>=2; 空洞证明时间拉长
	_ = small
	return higher >= 2 && holeAge >= wait
}

// tlpProbeAfter 尾包探测间隔: max(SRTT+20ms, 1.15*SRTT)
func tlpProbeAfter(srtt time.Duration) time.Duration {
	if srtt <= 0 {
		return 0
	}
	return maxDur(srtt+20*time.Millisecond, srtt*115/100)
}

func (s *session) onAck(a *ackBlock) {
	s.mu.Lock()
	s.m.ackRecv++
	now := time.Now()
	stale := a.base < s.maxAckBase
	if a.base > s.maxAckBase {
		s.maxAckBase = a.base
	}
	// SACK 已确认的段立即删除(旧版只删 seq<base, 已确认段长期留在
	// unacked 里被反复扫描; 窗口外段更被 RTO 当丢失反复重传).
	for seq, sg := range s.unacked {
		if a.has(seq) {
			sg.acked = true // 影子/RTO 检查靠此标记, 旧版从不置位
			// FrameSeq ACK does not identify which copy arrived. FEC can precede
			// the original DATA; protected frames must not supply RTT samples.
			// PING/PONG remains an unambiguous RTT source for protected traffic.
			if sg.retries == 0 && !sg.inFEC && !sg.shadowSent && !sg.sentAt.IsZero() {
				// ACK delayMs 是首个待确认包的等待时长, 对后到帧全额扣除
				// 会把 RTT 采样压到真实值以下(min_rtt 曾被压到 53ms),
				// 污染 srtt/min 并触发误降速. 最多扣 5ms.
				d := time.Duration(a.delayMs) * time.Millisecond
				if d > 5*time.Millisecond {
					d = 5 * time.Millisecond
				}
				s.sampleRTTLocked(now.Sub(sg.sentAt) - d)
			}
			s.unackedByt -= len(sg.pay)
			delete(s.unacked, seq)
		}
	}
	var fast []*seg
	if !stale {
		// 快重传: 空洞须被 SACK 持续证明 >=20ms(排除单纯乱序),
		// higher>=2, 每 ACK 最多 2 段, 且受救援总预算约束.
		var holes []*seg
		for seq, sg := range s.unacked {
			if sg.sentAt.IsZero() || sg.queuedResc || seq >= a.base+256 {
				continue
			}
			higher := 0
			for i := uint64(1); i < 256; i++ {
				if a.base+i > seq && a.has(a.base+i) {
					higher++
				}
			}
			if higher == 0 {
				sg.holeSince = time.Time{}
				continue
			}
			if sg.holeSince.IsZero() {
				sg.holeSince = now
			}
			// v2.1.6: FEC/影子恢复后空洞证明缩短到约30ms
			// (srtt/4, clamp 25~40ms), FEC 没救回的空洞更早快重传.
			holeWait := s.srtt / 4
			if holeWait < 25*time.Millisecond {
				holeWait = 25 * time.Millisecond
			}
			if holeWait > 40*time.Millisecond {
				holeWait = 40 * time.Millisecond
			}
			// 重复快重传: 旧版要求 ACK base 推进, 空洞本身卡住 base 时
			// 第一发快重传若丢失就再也触发不了, 只能等 RTO.
			// 改为距上次 >=max(srtt,100ms) 即可重发.
			repeatWait := s.srtt * 5 / 4
			if repeatWait < 150*time.Millisecond {
				repeatWait = 150 * time.Millisecond
			}
			if fastRetransDue(higher, now.Sub(sg.holeSince), holeWait, sg.small) &&
				(sg.lastFast.IsZero() || now.Sub(sg.lastFast) >= repeatWait) {
				holes = append(holes, sg)
			}
		}
		sort.Slice(holes, func(i, j int) bool { return holes[i].seq < holes[j].seq })
		for _, sg := range holes {
			if len(fast) >= 2 {
				break
			}
			// 熔断期只放行最旧空洞的快重传(卡住 base 的那一个),
			// 其余暂停; 否则空洞等 RTO 期间 SACK 窗口溢出滚雪球.
			allowFuse := len(fast) == 0
			if s.rescueFuse && !allowFuse {
				break
			}
			if !s.consumeRescueLocked(now, allowFuse && s.rescueFuse) {
				break
			}
			sg.lastFast = now
			sg.lastFastAt = a.base
			sg.holeSince = time.Time{}
			sg.retries++
			sg.nextRetry = now.Add(s.rtoLocked())
			s.m.resentFast++
			fast = append(fast, sg)
		}
	}
	s.mu.Unlock()
	for _, sg := range fast {
		if !s.sendSeg(sg, false, true) {
			s.mu.Lock()
			s.m.resentFast--
			s.mu.Unlock()
		}
	}
}

// ---- 定时器: RTO / ACK刷 / FEC刷 / 速率 / 熔断 / 心跳 / 超时 ----
func (s *session) ticker() {
	t := time.NewTicker(2 * time.Millisecond)
	defer t.Stop()
	var lastPing time.Time // Probe immediately instead of waiting five seconds.
	lastRate := time.Now()
	for {
		select {
		case <-s.done:
			return
		case now := <-t.C:
			s.mu.Lock()
			rto := s.rtoLocked()
			var due []*seg
			// RTO: 入队即推进 nextRetry 并标记 queuedResc, 同一段在
			// 副本真正发出前绝不重复入队(旧版每 2ms 重复入队成风暴).
			// 每 tick 最多 8 段, 且受救援总预算约束(RTO 熔断期可用).
			var overdue []*seg
			for _, sg := range s.unacked {
				if sg.acked || sg.queuedResc || sg.lastSent.IsZero() {
					continue
				}
				// SACK 窗口外的帧接收端可能已收到只是无法确认,
				// 2s 内不 RTO, 等 base 推进后自然确认.
				if sg.seq >= s.maxAckBase+256 && now.Sub(sg.lastSent) < 2*time.Second {
					continue
				}
				eff := rto
				for i := 0; i < sg.retries && eff < 1000*time.Millisecond; i++ {
					eff = eff * 3 / 2
				}
				if eff > 1000*time.Millisecond {
					eff = 1000 * time.Millisecond
				}
				if now.Sub(sg.lastSent) > eff && !now.Before(sg.nextRetry) {
					overdue = append(overdue, sg)
				}
			}
			sort.Slice(overdue, func(i, j int) bool { return overdue[i].seq < overdue[j].seq })
			for _, sg := range overdue {
				if len(due) >= 8 {
					break
				}
				if !s.consumeRescueLocked(now, true) {
					break
				}
				eff := rto
				for i := 0; i < sg.retries && eff < 1000*time.Millisecond; i++ {
					eff = eff * 3 / 2
				}
				if eff > 1000*time.Millisecond {
					eff = 1000 * time.Millisecond
				}
				sg.retries++
				sg.nextRetry = now.Add(eff)
				s.m.resentRTO++
				due = append(due, sg)
			}
			// TLP: 限频(间隔至少 max(probe,200ms)), 熔断期暂停, 受总预算约束.
			if probe := tlpProbeAfter(s.srtt); probe > 0 && len(due) == 0 && !s.rescueFuse {
				var oldest *seg
				for _, sg := range s.unacked {
					if sg.acked || sg.queuedResc || sg.lastSent.IsZero() {
						continue
					}
					if oldest == nil || sg.seq < oldest.seq {
						oldest = sg
					}
				}
				interval := probe
				if interval < 200*time.Millisecond {
					interval = 200 * time.Millisecond
				}
				if oldest != nil && now.Sub(oldest.lastSent) >= probe &&
					(oldest.lastTLP.IsZero() || now.Sub(oldest.lastTLP) >= interval) &&
					s.consumeRescueLocked(now, false) {
					oldest.lastTLP = now
					oldest.retries++
					oldest.nextRetry = now.Add(rto)
					s.m.resentFast++
					due = append(due, oldest)
				}
			}
			ackFlush := s.ackPending > 0 && now.Sub(s.ackSince) >= 2*time.Millisecond
			fecFlush := s.fecFlushDueLocked(now)
			// FEC 桶清理 300ms
			for k, b := range s.fecBuckets {
				if now.Sub(b.created) > 2*time.Second { // parity 跳队先到, 成员可能被 Pacer 延迟数百ms
					delete(s.fecBuckets, k)
				}
			}
			// recvRate 估算
			if now.Sub(s.recvRateAt) >= time.Second {
				if !s.recvRateAt.IsZero() {
					s.recvRateVal = uint32(float64(s.recvBytes) / now.Sub(s.recvRateAt).Seconds())
				}
				s.recvBytes = 0
				s.recvRateAt = now
			}
			// 影子熔断: SRTT>minRTT+60ms 持续3s
			if s.minRTT > 0 && s.srtt > s.minRTT+60*time.Millisecond {
				if s.fuseSince.IsZero() {
					s.fuseSince = now
				} else if now.Sub(s.fuseSince) > 3*time.Second {
					s.shadowFuse = true
				}
			} else {
				s.fuseSince = time.Time{}
				s.shadowFuse = false
			}
			pingInterval := time.Second
			if s.srtt == 0 {
				pingInterval = 250 * time.Millisecond
			}
			// Lost probes must not accumulate for the lifetime of a session.
			for seq, sent := range s.pingAt {
				if now.Sub(sent) > 10*time.Second {
					delete(s.pingAt, seq)
					delete(s.pingVia, seq)
				}
			}
			idle := now.Sub(s.lastRecv)
			s.mu.Unlock()

			for _, sg := range due {
				s.sendSeg(sg, false, true)
			}
			if ackFlush {
				s.sendAckNow()
			}
			if fecFlush {
				s.fecFlush()
			}
			if now.Sub(lastRate) >= 250*time.Millisecond {
				lastRate = now
				s.rateControl(now)
			}
			if lastPing.IsZero() || now.Sub(lastPing) >= pingInterval {
				lastPing = now
				s.sendPing(nil)
			}
			if idle > 60*time.Second {
				log.Printf("session %d idle timeout", s.sid)
				s.close()
				return
			}
		}
	}
}

func (s *session) sendPing(via chan struct{}) uint64 {
	s.mu.Lock()
	s.pingSeq++
	seq := s.pingSeq
	s.mu.Unlock()
	s.enqueue(0, hdrLen+8+tagLen, func() *frame {
		// Exclude local queue delay; rejected queue entries create no tracking.
		s.mu.Lock()
		s.pingAt[seq] = time.Now()
		if via != nil {
			s.pingVia[seq] = via
		}
		s.mu.Unlock()
		b := make([]byte, 8)
		binary.BigEndian.PutUint64(b, seq)
		return &frame{typ: pktPing, body: b}
	})
	return seq
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func (s *session) rateControl(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 1s 窗口: loss_rate 口径钳制 0~1(旧版重传可超发送, 出现 >1);
	// 救援占比过高触发熔断, 回落后渐进放开.
	if now.Sub(s.snapAt) >= time.Second {
		ds := s.m.sent - s.snapSent
		dr := s.m.resentRTO - s.snapResent
		rescue := (s.m.shadowSent + s.m.resentFast + s.m.resentRTO + s.m.fecSent) - s.snapRescue
		if ds > 20 {
			s.lossRate = clamp01(float64(dr) / float64(ds+dr))
			if s.lossRate > 0.12 && s.rateBps > s.rateFloor {
				s.rateBps *= 0.95
				if s.rateBps < s.rateFloor {
					s.rateBps = s.rateFloor
				}
				s.lastDegrade = now
			}
		} else if ds == 0 {
			s.lossRate = 0
		}
		// v2.1.5: 5s 滑动窗口占比 + 长迟滞. 旧版 1s 窗口+1s 最小时长
		// 造成半开<->全开近乎每秒振荡(199事件/3.8分钟).
		s.winData[s.winIdx] = ds
		s.winRescue[s.winIdx] = rescue
		s.winIdx = (s.winIdx + 1) % 5
		var wData, wRescue int64
		for i := 0; i < 5; i++ {
			wData += s.winData[i]
			wRescue += s.winRescue[i]
		}
		ratio := 0.0
		if wData > 0 {
			ratio = float64(wRescue) / float64(wData)
		}
		switch s.fuseLevel {
		case 0:
			if wData > 200 && ratio > 0.75 { // policer真丢包时救援占比~0.55属正常工作, 0.55触发反而堵fast致RTO回升
				s.fuseLevel, s.rescueFuse = 2, true
				s.fuseStartAt = now
				s.m.fuseEvents++
				log.Printf("救援熔断开启 winRescue=%d winData=%d ratio=%.2f", wRescue, wData, ratio)
			}
		case 2: // 全熔断最少 5s
			if now.Sub(s.fuseStartAt) >= 5*time.Second && (ratio < 0.50 || now.Sub(s.fuseStartAt) >= 15*time.Second) {
				s.fuseLevel = 1
				s.fuseHalfAt = now
				s.m.fuseEvents++
				log.Printf("救援熔断半开 ratio=%.2f", ratio)
			}
		case 1: // 半开最少 5s, 回全开阈值 0.70 与解除 0.30 拉开
			if ratio > 0.90 && now.Sub(s.fuseHalfAt) >= 5*time.Second {
				s.fuseLevel = 2
				s.fuseStartAt = now
				s.m.fuseEvents++
				log.Printf("救援熔断回全开 ratio=%.2f", ratio)
			} else if now.Sub(s.fuseHalfAt) >= 5*time.Second && ratio < 0.40 {
				s.fuseLevel, s.rescueFuse = 0, false
				s.m.fuseEvents++
				log.Printf("救援熔断解除 ratio=%.2f", ratio)
			} else if now.Sub(s.fuseHalfAt) >= 20*time.Second {
				s.fuseLevel, s.rescueFuse = 0, false
				s.m.fuseEvents++
				log.Printf("救援熔断超时解除 ratio=%.2f", ratio)
			}
		}
		s.snapSent = s.m.sent
		s.snapResent = s.m.resentRTO
		s.snapRescue = s.m.shadowSent + s.m.resentFast + s.m.resentRTO + s.m.fecSent
		s.snapAt = now
	}
	if s.minRTT == 0 || s.srtt == 0 {
		return
	}
	// v2.1.1: 降速门槛放宽(+30ms), 恢复门槛放宽(+18ms/1s, +2Mbps/s),
	// 避免旧版卡在下限不恢复. loss_rate 不再单独触发降速(口径易失真).
	bad := s.srtt > s.minRTT+55*time.Millisecond
	if bad {
		s.goodSince = time.Time{}
		if now.Sub(s.lastDegrade) >= time.Second && s.rateBps > s.rateFloor {
			s.rateBps *= 0.95
			if s.rateBps < s.rateFloor {
				s.rateBps = s.rateFloor
			}
			s.lastDegrade = now
		}
		return
	}
	if s.srtt < s.minRTT+35*time.Millisecond {
		if s.goodSince.IsZero() {
			s.goodSince = now
		} else if now.Sub(s.goodSince) >= 250*time.Millisecond && now.Sub(s.lastRecover) >= 250*time.Millisecond && s.rateBps < s.rateCap {
			s.rateBps += 1e6 / 8 // +1Mbps/0.5s 平滑恢复, 不长期贴下限
			if s.rateBps > s.rateCap {
				s.rateBps = s.rateCap
			}
			s.lastRecover = now
		}
	} else {
		s.goodSince = time.Time{}
	}
}

// ---- 客户端端口跳跃 ----
func (s *session) hopLoop() {
	port := 39565
	for {
		wait := 45*time.Second + time.Duration(time.Now().UnixNano()%30)*time.Second // 60±15s
		if os.Getenv("YLTP_HOP_TEST") != "" {
			wait = 3 * time.Second
		}
		select {
		case <-time.After(wait):
		case <-s.done:
			return
		}
		span := s.hopSpan
		if span <= 0 {
			span = 100
		}
		newPort := s.hopBase + int(time.Now().UnixNano()%int64(span))
		if newPort == port {
			continue
		}
		peer, err := net.ResolveUDPAddr("udp", net.JoinHostPort(s.serverH, itoa(newPort)))
		if err != nil {
			continue
		}
		network := "udp6"
		if peer.IP.To4() != nil {
			network = "udp4"
		}
		newUDP, err := net.ListenUDP(network, nil)
		if err != nil {
			continue
		}
		newUDP.SetReadBuffer(4 << 20)
		newUDP.SetWriteBuffer(4 << 20)
		if s.closed.Load() {
			newUDP.Close()
			return
		}
		go s.recvLoop(newUDP)
		// PING 确认(Make-Before-Break)
		confirm := make(chan struct{})
		s.mu.Lock()
		s.pingSeq++
		seq := s.pingSeq
		s.pingAt[seq] = time.Now()
		s.pingVia[seq] = confirm
		s.mu.Unlock()
		b := make([]byte, 8)
		binary.BigEndian.PutUint64(b, seq)
		s.transmitVia(&frame{typ: pktPing, body: b}, newUDP, peer)
		select {
		case <-confirm:
			s.muConn.Lock()
			if s.closed.Load() {
				s.muConn.Unlock()
				newUDP.Close()
				return
			}
			old := s.udp
			s.udp, s.peer = newUDP, peer
			s.muConn.Unlock()
			port = newPort
			s.mu.Lock()
			s.m.hops++
			s.mu.Unlock()
			log.Printf("端口跳跃成功 -> %d", newPort)
			go func() {
				t := time.NewTimer(2 * time.Second) // 旧 socket drain
				defer t.Stop()
				select {
				case <-t.C:
				case <-s.done:
				}
				if old != nil {
					old.Close()
				}
			}()
		case <-time.After(3 * time.Second):
			newUDP.Close()
			log.Printf("端口跳跃确认超时, 保持 %d", port)
		case <-s.done:
			newUDP.Close()
			return
		}
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func (s *session) recvLoop(udp *net.UDPConn) {
	buf := make([]byte, 65536)
	for {
		n, from, err := udp.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if s.closed.Load() {
			return
		}
		pkt := append([]byte{}, buf[:n]...)
		s.onPacket(pkt, from)
	}
}

func (s *session) metricsLoop() {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			s.mu.Lock()
			m := map[string]any{
				"yltp": "v2", "sid": s.sid, "server": s.isServer,
				"srtt_ms": s.srtt.Milliseconds(), "min_rtt_ms": s.minRTT.Milliseconds(),
				"rttvar_ms": s.rttvar.Milliseconds(), "loss_rate": s.lossRate,
				"sent": s.m.sent, "sent_data": s.m.sent, "recv": s.m.recv, "dup": s.m.dup,
				"ack_sent": s.m.ackSent, "ack_recv": s.m.ackRecv, "dup_shadow": s.m.dupShadow, "rx_dup_retrans": s.m.rxDupRetrans, "suppressed": s.m.suppressed, "fuse_level": s.fuseLevel,
				"rescue_fuse": s.rescueFuse, "fuse_events": s.m.fuseEvents, "unacked": len(s.unacked),
				"shadow_sent": s.m.shadowSent, "shadow_saved": s.m.shadowSaved,
				"fec_sent": s.m.fecSent, "fec_recovered": s.m.fecRecovered,
				"fast_retrans": s.m.resentFast, "rto_retrans": s.m.resentRTO,
				"pacer_mbps": s.rateBps * 8 / 1e6, "hops": s.m.hops,
				"ack_base": s.maxAckBase, "recv_next": s.recvNext,
				"recv_buf": len(s.recvBuf), "seal_fail": s.m.sealFail,
				"unacked_span": s.nextSeq - s.maxAckBase,
				"auth_drop":    atomic.LoadInt64(&s.m.authDrop),
			}
			s.mu.Unlock()
			b, _ := json.Marshal(m)
			log.Printf("%s", b)
		}
	}
}

func (s *session) beginClose() bool {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed.Swap(true) {
		return false
	}
	close(s.done)
	s.writeCond.Broadcast()
	return true
}

func (s *session) finishClose() {
	if s.tcp != nil {
		s.tcp.Close()
	}
	if !s.isServer {
		// Client sessions own their current UDP socket. Closing it wakes a
		// recvLoop blocked in ReadFromUDP; server sessions share one socket.
		s.muConn.Lock()
		udp := s.udp
		s.udp, s.peer = nil, nil
		s.muConn.Unlock()
		if udp != nil {
			udp.Close()
		}
	}
	s.mu.Lock()
	log.Printf("session %d closed sent=%d recv=%d dup=%d shadow_saved=%d fec_recovered=%d fast=%d rto=%d srtt=%v",
		s.sid, s.m.sent, s.m.recv, s.m.dup, s.m.shadowSaved, s.m.fecRecovered, s.m.resentFast, s.m.resentRTO, s.srtt)
	s.mu.Unlock()
	if s.onClose != nil {
		s.onClose()
	}
}

func (s *session) close() {
	if s.beginClose() {
		s.finishClose()
	}
}
