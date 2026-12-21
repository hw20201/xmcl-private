// YLTP v2 协议层: 帧格式 / 握手 / 密钥派生 / ACK 块 / 抗重放
package main

import (
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

const (
	protoVer   = 2
	hdrLen     = 22 // VersionType1 Flags1 SessionID8 Epoch4 PacketNum8
	tagLen     = 16
	maxUDPPkt  = 1220
	maxPayload = 1120 // 单帧 TCP 载荷上限
	ackBlkLen  = 46   // AckBase8 AckDelay2 RecvRate4 SackBitmap32
	helloLen   = 126  // 22 + pub32 + nonce16 + ts8 + pad16 + hmac32

	pktHello = 1
	pktData  = 2
	pktAck   = 3
	pktFEC   = 4
	pktPing  = 5
	pktPong  = 6
	pktClose = 7

	flagAckPiggy = 1 << 0 // body 前 46B 为 ACK 块
	flagShadow   = 1 << 1 // 影子副本

	dirC2S = 0x01
	dirS2C = 0x02
)

var psk []byte // sha256(key.txt 内容), 32B

func initPSK(key string) {
	initPSKBytes([]byte(key))
}

func initPSKBytes(key []byte) {
	h := sha256.Sum256(key)
	psk = h[:]
}

// HKDF-SHA256 (RFC 5869) 手写实现, 避免依赖版本差异
func hkdfSHA256(ikm, salt, info []byte, length int) []byte {
	if salt == nil {
		salt = make([]byte, sha256.Size)
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write(ikm)
	prk := mac.Sum(nil)
	var out, t []byte
	for i := byte(1); len(out) < length; i++ {
		mac = hmac.New(sha256.New, prk)
		mac.Write(t)
		mac.Write(info)
		mac.Write([]byte{i})
		t = mac.Sum(nil)
		out = append(out, t...)
	}
	return out[:length]
}

func deriveKeys(shared, clientNonce, serverNonce []byte, epoch uint32) (keyC2S, keyS2C []byte) {
	ikm := append(append([]byte{}, shared...), psk...)
	salt := append(append([]byte{}, clientNonce...), serverNonce...)
	keyC2S = hkdfSHA256(ikm, salt, []byte(fmt.Sprintf("yltp-v2 c2s epoch=%d", epoch)), 32)
	keyS2C = hkdfSHA256(ikm, salt, []byte(fmt.Sprintf("yltp-v2 s2c epoch=%d", epoch)), 32)
	return
}

// ---- HELLO ----
type helloMsg struct {
	isServer bool
	sid      uint64
	epoch    uint32
	pub      []byte
	nonce    []byte
	ts       int64
	raw      []byte
}

func buildHello(isServer bool, sid uint64, epoch uint32, priv *ecdh.PrivateKey, nonce []byte) []byte {
	pkt := make([]byte, helloLen)
	pkt[0] = protoVer<<4 | pktHello
	if isServer {
		pkt[1] = 1 // flags bit0: server hello
	}
	binary.BigEndian.PutUint64(pkt[2:], sid)
	binary.BigEndian.PutUint32(pkt[10:], epoch)
	// PacketNum 14:22 = 0
	copy(pkt[22:54], priv.PublicKey().Bytes())
	copy(pkt[54:70], nonce)
	binary.BigEndian.PutUint64(pkt[70:78], uint64(time.Now().Unix()))
	rand.Read(pkt[78:94]) // 填充
	mac := hmac.New(sha256.New, psk)
	mac.Write(pkt[:94])
	copy(pkt[94:126], mac.Sum(nil))
	return pkt
}

func parseHello(pkt []byte) (*helloMsg, bool) {
	if len(pkt) != helloLen || pkt[0] != protoVer<<4|pktHello {
		return nil, false
	}
	mac := hmac.New(sha256.New, psk)
	mac.Write(pkt[:94])
	if !hmac.Equal(mac.Sum(nil), pkt[94:126]) {
		return nil, false
	}
	ts := int64(binary.BigEndian.Uint64(pkt[70:78]))
	if d := time.Now().Unix() - ts; d > 60 || d < -60 {
		return nil, false
	}
	return &helloMsg{
		isServer: pkt[1]&1 != 0,
		sid:      binary.BigEndian.Uint64(pkt[2:]),
		epoch:    binary.BigEndian.Uint32(pkt[10:]),
		pub:      append([]byte{}, pkt[22:54]...),
		nonce:    append([]byte{}, pkt[54:70]...),
		ts:       ts,
		raw:      append([]byte{}, pkt...),
	}, true
}

// 防重放缓存: hello 指纹 120s
type replayCache struct {
	mu sync.Mutex
	m  map[[32]byte]time.Time
}

func newReplayCache() *replayCache { return &replayCache{m: map[[32]byte]time.Time{}} }

// check 返回 true 表示新包(并登记), false 表示重放
func (r *replayCache) check(pkt []byte) bool {
	h := sha256.Sum256(pkt[22:94]) // pub+nonce+ts+pad
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, exp := range r.m {
		if now.After(exp) {
			delete(r.m, k)
		}
	}
	if _, ok := r.m[h]; ok {
		return false
	}
	r.m[h] = now.Add(120 * time.Second)
	return true
}

// ---- 数据帧 ----
type frame struct {
	typ    byte
	flags  byte
	sid    uint64
	epoch  uint32
	pktNum uint64
	body   []byte // 解密后明文 body (含可能的 ACK 捎带块)
}

func nonceFor(dir byte, epoch uint32, pktNum uint64) []byte {
	n := make([]byte, chacha20poly1305.NonceSize)
	n[0] = dir
	n[1] = byte(epoch >> 16)
	n[2] = byte(epoch >> 8)
	n[3] = byte(epoch)
	binary.BigEndian.PutUint64(n[4:], pktNum)
	return n
}

func sealFrame(key []byte, dir byte, f *frame) ([]byte, error) {
	aead, err := chacha20poly1305.New(key)
	if err != nil {
		return nil, err
	}
	hdr := make([]byte, hdrLen)
	hdr[0] = protoVer<<4 | f.typ
	hdr[1] = f.flags
	binary.BigEndian.PutUint64(hdr[2:], f.sid)
	binary.BigEndian.PutUint32(hdr[10:], f.epoch)
	binary.BigEndian.PutUint64(hdr[14:], f.pktNum)
	out := append([]byte{}, hdr...)
	out = aead.Seal(out, nonceFor(dir, f.epoch, f.pktNum), f.body, hdr)
	if len(out) > maxUDPPkt {
		return nil, errors.New("packet too large")
	}
	return out, nil
}

// openFrame 只做结构解析; AEAD 验证需会话密钥, 由调用方用 openWithKey
func parseHeader(pkt []byte) (*frame, bool) {
	if len(pkt) < hdrLen+tagLen || len(pkt) > maxUDPPkt || pkt[0]>>4 != protoVer {
		return nil, false
	}
	return &frame{
		typ: pkt[0] & 0x0f, flags: pkt[1],
		sid:    binary.BigEndian.Uint64(pkt[2:]),
		epoch:  binary.BigEndian.Uint32(pkt[10:]),
		pktNum: binary.BigEndian.Uint64(pkt[14:]),
	}, true
}

func openWithKey(key []byte, dir byte, pkt []byte, f *frame) bool {
	aead, err := chacha20poly1305.New(key)
	if err != nil {
		return false
	}
	body, err := aead.Open(nil, nonceFor(dir, f.epoch, f.pktNum), pkt[hdrLen:], pkt[:hdrLen])
	if err != nil {
		return false
	}
	f.body = body
	return true
}

// ---- ACK 块 ----
type ackBlock struct {
	base     uint64 // 接收端期望的下一个 FrameSeq
	delayMs  uint16
	recvRate uint32   // B/s
	bitmap   [32]byte // bit i (i>=1): base+i 已收到
}

func (a *ackBlock) encode() []byte {
	b := make([]byte, ackBlkLen)
	binary.BigEndian.PutUint64(b[0:], a.base)
	binary.BigEndian.PutUint16(b[8:], a.delayMs)
	binary.BigEndian.PutUint32(b[10:], a.recvRate)
	copy(b[14:], a.bitmap[:])
	return b
}

func decodeAck(b []byte) (*ackBlock, bool) {
	if len(b) < ackBlkLen {
		return nil, false
	}
	a := &ackBlock{
		base:     binary.BigEndian.Uint64(b[0:]),
		delayMs:  binary.BigEndian.Uint16(b[8:]),
		recvRate: binary.BigEndian.Uint32(b[10:]),
	}
	copy(a.bitmap[:], b[14:46])
	return a, true
}

func (a *ackBlock) has(seq uint64) bool {
	if seq < a.base {
		return true
	}
	i := seq - a.base
	if i == 0 || i >= 256 {
		return false
	}
	return a.bitmap[i/8]&(1<<(i%8)) != 0
}

func (a *ackBlock) set(seq uint64) {
	i := seq - a.base
	if i == 0 || i >= 256 {
		return
	}
	a.bitmap[i/8] |= 1 << (i % 8)
}

// ---- PacketNum 抗重放窗口 (1024) ----
type pktWindow struct {
	max  uint64
	seen bool
	bits [16]uint64 // bit k: max-k 已收到
}

func (w *pktWindow) checkAndMark(n uint64) bool {
	if !w.seen {
		w.seen, w.max = true, n
		w.bits[0] = 1
		return true
	}
	if n > w.max {
		shift := n - w.max
		if shift >= 1024 {
			w.bits = [16]uint64{}
		} else {
			// 整体右移 shift 位
			wordShift, bitShift := int(shift/64), uint(shift%64)
			var nb [16]uint64
			for i := 15; i >= 0; i-- {
				var v uint64
				if i-wordShift >= 0 {
					v = w.bits[i-wordShift] << bitShift
					if bitShift > 0 && i-wordShift-1 >= 0 {
						v |= w.bits[i-wordShift-1] >> (64 - bitShift)
					}
				}
				nb[i] = v
			}
			w.bits = nb
		}
		w.max = n
		w.bits[0] |= 1
		return true
	}
	d := w.max - n
	if d >= 1024 {
		return false
	}
	if w.bits[d/64]&(1<<(d%64)) != 0 {
		return false
	}
	w.bits[d/64] |= 1 << (d % 64)
	return true
}
