package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"net"
	"testing"
	"time"
)

func TestHKDFVector(t *testing.T) {
	// RFC 5869 Test Case 1 (SHA-256)
	ikm, _ := hex.DecodeString("0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b")
	salt, _ := hex.DecodeString("000102030405060708090a0b0c")
	info, _ := hex.DecodeString("f0f1f2f3f4f5f6f7f8f9")
	want, _ := hex.DecodeString("3cb25f25faacd57a90434f64d0362f2a2d2d0a90cf1a5a4c5db02d56ecc4c5bf34007208d5b887185865")
	got := hkdfSHA256(ikm, salt, info, 42)
	if !bytes.Equal(got, want) {
		t.Fatalf("hkdf mismatch %x", got)
	}
}

func TestHelloAndDerive(t *testing.T) {
	initPSK("testkey")
	curve := ecdh.X25519()
	cPriv, _ := curve.GenerateKey(rand.Reader)
	sPriv, _ := curve.GenerateKey(rand.Reader)
	cNonce := make([]byte, 16)
	sNonce := make([]byte, 16)
	rand.Read(cNonce)
	rand.Read(sNonce)
	hello := buildHello(false, 12345, 0, cPriv, cNonce)
	if len(hello) != 126 {
		t.Fatalf("hello len %d", len(hello))
	}
	h, ok := parseHello(hello)
	if !ok || h.sid != 12345 || h.isServer {
		t.Fatalf("parse hello ok=%v %+v", ok, h)
	}
	// 篡改应验签失败
	hello[30] ^= 1
	if _, ok := parseHello(hello); ok {
		t.Fatal("tampered hello accepted")
	}
	// 双方派生一致
	cPub, _ := curve.NewPublicKey(cPriv.PublicKey().Bytes())
	sPub, _ := curve.NewPublicKey(sPriv.PublicKey().Bytes())
	sharedC, _ := cPriv.ECDH(sPub)
	sharedS, _ := sPriv.ECDH(cPub)
	kc1, ks1 := deriveKeys(sharedC, cNonce, sNonce, 7)
	kc2, ks2 := deriveKeys(sharedS, cNonce, sNonce, 7)
	if !bytes.Equal(kc1, kc2) || !bytes.Equal(ks1, ks2) || bytes.Equal(kc1, ks1) {
		t.Fatal("derive mismatch")
	}
}

func TestFrameSealOpen(t *testing.T) {
	initPSK("testkey")
	key := hkdfSHA256([]byte("ikm"), []byte("salt"), []byte("info"), 32)
	f := &frame{typ: pktData, flags: flagShadow, sid: 999, epoch: 42, pktNum: 100, body: []byte("hello mc")}
	pkt, err := sealFrame(key, dirC2S, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(pkt) > maxUDPPkt {
		t.Fatalf("pkt too large %d", len(pkt))
	}
	g, ok := parseHeader(pkt)
	if !ok || g.sid != 999 || g.epoch != 42 || g.pktNum != 100 || g.flags&flagShadow == 0 {
		t.Fatalf("header %+v ok=%v", g, ok)
	}
	if !openWithKey(key, dirC2S, pkt, g) || string(g.body) != "hello mc" {
		t.Fatal("open failed")
	}
	// 方向错应失败
	g2, _ := parseHeader(pkt)
	if openWithKey(key, dirS2C, pkt, g2) {
		t.Fatal("wrong direction accepted")
	}
	// 最大载荷不超限: 1120 + ACK捎带46 + seq8
	big := &frame{typ: pktData, sid: 1, epoch: 1, pktNum: 1, body: make([]byte, 46+8+maxPayload)}
	pkt, err = sealFrame(key, dirS2C, big)
	if err != nil || len(pkt) > maxUDPPkt {
		t.Fatalf("big pkt len=%d err=%v", len(pkt), err)
	}
}

func TestAckBitmap(t *testing.T) {
	a := &ackBlock{base: 100}
	a.set(101)
	a.set(103)
	a.set(355)
	b := a.encode()
	if len(b) != 46 {
		t.Fatalf("ack len %d", len(b))
	}
	c, ok := decodeAck(b)
	if !ok || !c.has(99) || c.has(100) || !c.has(101) || c.has(102) || !c.has(103) || !c.has(355) {
		t.Fatalf("ack bitmap wrong %+v", c)
	}
}

func TestFECRecover(t *testing.T) {
	members := []fecMember{
		{seq: 10, pay: bytes.Repeat([]byte{1}, 1120)},
		{seq: 11, pay: bytes.Repeat([]byte{2}, 500)},
		{seq: 12, pay: bytes.Repeat([]byte{3}, 1120)},
		{seq: 13, pay: bytes.Repeat([]byte{4}, 37)},
	}
	parity := fecParity(members)
	body := encodeFECBody(members, parity)
	if hdrLen+len(body)+tagLen > maxUDPPkt {
		t.Fatalf("fec pkt too large %d", hdrLen+len(body)+tagLen)
	}
	seqs, par, ok := decodeFECBody(body)
	if !ok || len(seqs) != 4 {
		t.Fatal("decode fec body")
	}
	for drop := 0; drop < 4; drop++ {
		var known []fecMember
		for i, m := range members {
			if i != drop {
				known = append(known, m)
			}
		}
		rec, ok := fecRecover(par, known)
		if !ok || rec.seq != members[drop].seq || !bytes.Equal(rec.pay, members[drop].pay) {
			t.Fatalf("recover drop=%d ok=%v seq=%d", drop, ok, rec.seq)
		}
	}
}

func TestPktWindow(t *testing.T) {
	var w pktWindow
	for _, n := range []uint64{10, 11, 13, 12} {
		if !w.checkAndMark(n) {
			t.Fatalf("pkt %d rejected", n)
		}
	}
	if w.checkAndMark(11) {
		t.Fatal("replay accepted")
	}
	if !w.checkAndMark(2000) {
		t.Fatal("jump rejected")
	}
	if w.checkAndMark(10) {
		t.Fatal("old pkt accepted")
	}
	if !w.checkAndMark(1999) {
		t.Fatal("in-window rejected")
	}
}

func TestShadowDedup(t *testing.T) {
	// 接收端: 原包丢失、影子先到 -> 交付且 shadow_saved 计数; 原包迟到 -> dup
	initPSK("testkey")
	kc, ks := deriveKeys([]byte("shared"), make([]byte, 16), make([]byte, 16), 1)
	s := newSession(1, 1, true, kc, ks, nil, nil, &fakeConn{})
	s.onData(0, []byte("move"), true)
	if s.m.shadowSaved != 1 || s.recvNext != 1 {
		t.Fatalf("shadow_saved=%d recvNext=%d", s.m.shadowSaved, s.recvNext)
	}
	s.onData(0, []byte("move"), false)
	if s.m.dup != 1 || s.recvNext != 1 {
		t.Fatalf("dup=%d recvNext=%d", s.m.dup, s.recvNext)
	}
}

type fakeConn struct{ buf bytes.Buffer }

func (f *fakeConn) Read(b []byte) (int, error)         { return 0, nil }
func (f *fakeConn) Write(b []byte) (int, error)        { return f.buf.Write(b) }
func (f *fakeConn) Close() error                       { return nil }
func (f *fakeConn) LocalAddr() net.Addr                { return nil }
func (f *fakeConn) RemoteAddr() net.Addr               { return nil }
func (f *fakeConn) SetDeadline(t time.Time) error      { return nil }
func (f *fakeConn) SetReadDeadline(t time.Time) error  { return nil }
func (f *fakeConn) SetWriteDeadline(t time.Time) error { return nil }

func TestOptParams(t *testing.T) {
	if smallThresh != 512 || padThresh != 240 {
		t.Fatalf("thresh %d/%d", smallThresh, padThresh)
	}
	if shadowDelayFor(0) != 4*time.Millisecond {
		t.Fatal("shadow delay floor")
	}
	if shadowDelayFor(20*time.Millisecond) != 4*time.Millisecond {
		t.Fatal("shadow delay low-RTT floor")
	}
	if shadowDelayFor(130*time.Millisecond) != 25*time.Millisecond {
		t.Fatal("shadow delay RTT-scaled cap")
	}
	// 快重传: higher>=2 且空洞持续达标(v2.1.4证明时间拉长在onAck)
	if !fastRetransDue(2, 20*time.Millisecond, 20*time.Millisecond, true) {
		t.Fatal("fast small >=2")
	}
	if !fastRetransDue(2, 20*time.Millisecond, 20*time.Millisecond, false) {
		t.Fatal("fast large >=2")
	}
	if fastRetransDue(2, 5*time.Millisecond, 20*time.Millisecond, true) {
		t.Fatal("fast hole too young")
	}
	if fastRetransDue(1, time.Second, 20*time.Millisecond, true) {
		t.Fatal("fast single-hole closed")
	}
	if fastRetransDue(0, time.Second, 20*time.Millisecond, true) {
		t.Fatal("fast 0")
	}
	if clamp01(1.7) != 1 || clamp01(-0.5) != 0 || clamp01(0.3) != 0.3 {
		t.Fatal("clamp01")
	}
	if maxUnackedSeg >= 256 {
		t.Fatal("window must stay below SACK256")
	}
	// TLP: max(SRTT+20ms, 1.15*SRTT)
	if tlpProbeAfter(130*time.Millisecond) != 150*time.Millisecond {
		t.Fatal("tlp 130")
	}
	if tlpProbeAfter(200*time.Millisecond) != 230*time.Millisecond {
		t.Fatal("tlp 200")
	}
	if tlpProbeAfter(0) != 0 {
		t.Fatal("tlp 0")
	}
	// 下行/上行影子预算与 Pacer 上限
	srv := newSession(1, 1, true, make([]byte, 32), make([]byte, 32), nil, nil, nil)
	if srv.shadowPPS != 45 || srv.rateCap != 12e6/8 || srv.rateFloor != 6e6/8 || srv.rescuePPS != 25 {
		t.Fatalf("server params pps=%v cap=%v floor=%v", srv.shadowPPS, srv.rateCap, srv.rateFloor)
	}
	cli := newSession(2, 1, false, make([]byte, 32), make([]byte, 32), nil, nil, nil)
	if cli.shadowPPS != 60 {
		t.Fatalf("client pps=%v", cli.shadowPPS)
	}
}
