package whep

import (
	"bytes"
	"slices"
	"time"

	"github.com/pion/rtp"
)

// SRTP や UDP のヘッダを足しても小さな MTU に収まるペイロード長.
const maxPayload = 1188
const h264Clock = 90_000

type packetizer struct {
	sequence uint16
	offset   uint32
}

// timestamp は, フレームを捨てても 90 kHz の時刻が受信時刻に追従するようにする.
// 先に秒を分け, 乗算のオーバーフローを避ける. RTP の 32 ビットの周回はそのまま使う.
func (p *packetizer) timestamp(ns int64) uint32 {
	sec, rem := ns/int64(time.Second), ns%int64(time.Second)
	return p.offset + uint32(sec*h264Clock+rem*h264Clock/int64(time.Second))
}

// writeFrame は, Annex-B の NAL の内容と順序を保ち, 大きい NAL だけ FU-A に分ける.
func (p *packetizer) writeFrame(data []byte, ns int64, write func(*rtp.Packet) error) error {
	start := []byte{0, 0, 1}
	_, data, found := bytes.Cut(data, start)
	if !found {
		return nil
	}
	var nals [][]byte
	for nal := range bytes.SplitSeq(data, start) {
		if nal = bytes.TrimRight(nal, "\x00"); len(nal) != 0 {
			nals = append(nals, nal)
		}
	}
	packet := rtp.Packet{Header: rtp.Header{Version: 2, Timestamp: p.timestamp(ns)}}
	for i, nal := range nals {
		lastNAL := i == len(nals)-1
		if len(nal) <= maxPayload {
			packet.Payload = nal
			packet.Marker = lastNAL
			packet.SequenceNumber = p.sequence
			p.sequence++
			if err := write(&packet); err != nil {
				return err
			}
			continue
		}

		// FU-A は, 元の NAL ヘッダを先頭と末尾のフラグ付きで表す.
		var fragment [maxPayload]byte
		fragment[0] = nal[0]&0xe0 | 28
		startBit := byte(0x80)
		remaining := len(nal) - 1
		for chunk := range slices.Chunk(nal[1:], maxPayload-2) {
			remaining -= len(chunk)
			fragment[1] = nal[0]&0x1f | startBit
			startBit = 0
			if remaining == 0 {
				fragment[1] |= 0x40
			}
			copy(fragment[2:], chunk)
			packet.Payload = fragment[:2+len(chunk)]
			packet.Marker = lastNAL && remaining == 0
			packet.SequenceNumber = p.sequence
			p.sequence++
			if err := write(&packet); err != nil {
				return err
			}
		}
	}
	return nil
}
