// XOR-FEC: 大帧 4+1, V = FrameSeq8 || PayloadLen2 || Payload 补零异或
package main

import (
	"encoding/binary"
	"fmt"
	"time"
)

type fecMember struct {
	seq uint64
	pay []byte
}

// fecParity 计算校验向量, 长度 = 10 + max payload
func fecParity(members []fecMember) []byte {
	maxLen := 0
	for _, m := range members {
		if len(m.pay) > maxLen {
			maxLen = len(m.pay)
		}
	}
	v := make([]byte, 10+maxLen)
	for _, m := range members {
		var hdr [10]byte
		binary.BigEndian.PutUint64(hdr[0:], m.seq)
		binary.BigEndian.PutUint16(hdr[8:], uint16(len(m.pay)))
		for i := 0; i < 10; i++ {
			v[i] ^= hdr[i]
		}
		for i, b := range m.pay {
			v[10+i] ^= b
		}
	}
	return v
}

// fecRecover 用校验向量 + 已知成员恢复缺失成员
func fecRecover(parity []byte, known []fecMember) (fecMember, bool) {
	v := append([]byte{}, parity...)
	for _, m := range known {
		var hdr [10]byte
		binary.BigEndian.PutUint64(hdr[0:], m.seq)
		binary.BigEndian.PutUint16(hdr[8:], uint16(len(m.pay)))
		for i := 0; i < 10 && i < len(v); i++ {
			v[i] ^= hdr[i]
		}
		for i, b := range m.pay {
			if 10+i < len(v) {
				v[10+i] ^= b
			}
		}
	}
	if len(v) < 10 {
		return fecMember{}, false
	}
	seq := binary.BigEndian.Uint64(v[0:])
	plen := int(binary.BigEndian.Uint16(v[8:]))
	if plen > maxPayload || 10+plen > len(v) {
		return fecMember{}, false
	}
	return fecMember{seq: seq, pay: append([]byte{}, v[10:10+plen]...)}, true
}

// FEC_PARITY body: count1 || seqs[count]8 || vecLen2 || V
func encodeFECBody(members []fecMember, parity []byte) []byte {
	b := make([]byte, 0, 1+8*len(members)+2+len(parity))
	b = append(b, byte(len(members)))
	var tmp [8]byte
	for _, m := range members {
		binary.BigEndian.PutUint64(tmp[:], m.seq)
		b = append(b, tmp[:]...)
	}
	binary.BigEndian.PutUint16(tmp[:2], uint16(len(parity)))
	b = append(b, tmp[:2]...)
	b = append(b, parity...)
	return b
}

func decodeFECBody(b []byte) (seqs []uint64, parity []byte, ok bool) {
	if len(b) < 1 {
		return nil, nil, false
	}
	count := int(b[0])
	if count < 2 || count > 4 || len(b) < 1+8*count+2 {
		return nil, nil, false
	}
	for i := 0; i < count; i++ {
		seqs = append(seqs, binary.BigEndian.Uint64(b[1+8*i:]))
	}
	vl := int(binary.BigEndian.Uint16(b[1+8*count:]))
	if len(b) < 1+8*count+2+vl {
		return nil, nil, false
	}
	return seqs, b[1+8*count+2 : 1+8*count+2+vl], true
}

func fecKey(seqs []uint64) string { return fmt.Sprintf("%v", seqs) }

// 接收端解码桶
type fecBucket struct {
	seqs    []uint64
	parity  []byte
	created time.Time
}
