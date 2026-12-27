package whep

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

func TestRTPPacketization(t *testing.T) {
	header := []byte{0, 0, 0, 1, 0x09, 0xf0, 0, 0, 0, 1, 0x67, 1, 2}
	large := bytes.Repeat([]byte{0xab}, 2*(maxPayload-2))
	data := slices.Concat(header, []byte{0, 0, 1, 0x65}, large, []byte{0, 0, 1, 0x41, 3})
	p := packetizer{sequence: 65534, offset: 10}
	var packets []*rtp.Packet
	if err := p.writeFrame(data, int64(2*time.Hour), func(pkt *rtp.Packet) error {
		packets = append(packets, pkt.Clone())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := bytes.Join([][]byte{header[:6], {0, 0, 0, 1, 0x67, 1, 2}, {0, 0, 0, 1, 0x65}, large, {0, 0, 0, 1, 0x41, 3}}, nil)
	if len(packets) != 5 {
		t.Fatalf("パケット数は %d でした. 期待値は 5 です", len(packets))
	}
	var decoded []byte
	starts := 0
	var rx codecs.H264Packet
	for i, pkt := range packets {
		if pkt.Version != 2 || pkt.SequenceNumber != uint16(65534+i) ||
			pkt.Timestamp != 648000010 || pkt.Marker != (i == len(packets)-1) || len(pkt.Payload) > maxPayload {
			t.Fatalf("パケット %d のヘッダまたは長さが不正です: %+v, %d バイト", i, pkt.Header, len(pkt.Payload))
		}
		if pkt.Payload[0]&0x1f == 28 && pkt.Payload[1]&0x80 != 0 {
			starts++
		}
		nal, err := rx.Unmarshal(pkt.Payload)
		if err != nil {
			t.Fatal(err)
		}
		decoded = append(decoded, nal...)
	}
	if starts != 1 {
		t.Fatalf("開始ビットを持つフラグメントは %d 個でした. 期待値は 1 です", starts)
	}
	if !bytes.Equal(decoded, want) {
		t.Fatal("再構成した NAL が送信前の NAL と一致しません")
	}
}

func TestRTPTimestampGapAndWrap(t *testing.T) {
	p := packetizer{offset: ^uint32(0) - 500}
	t0 := int64(180*24*time.Hour + 750*time.Millisecond)
	// ナノ秒にクロック周波数を掛けると, 約 28 時間の稼働後にオーバーフローする.
	const ticks = (180*24*60*60*h264Clock + h264Clock*3/4) % (1 << 32)
	if got := p.timestamp(t0) - p.offset; got != ticks {
		t.Fatalf("180 日後は %d tick でした. 期待値は %d です", got, uint32(ticks))
	}
	if got := p.timestamp(t0 + int64(250*time.Millisecond)); got-p.timestamp(t0) != 22500 {
		t.Fatalf("250 ms の時刻差が 22500 tick になりませんでした: %d", got-p.timestamp(t0))
	}
	if first, next := p.timestamp(0), p.timestamp(int64(time.Second/30)); first != p.offset || next != 2498 {
		t.Fatalf("時刻の周回が不正です: %d, %d", first, next)
	}
}

func TestRTPWriteFailure(t *testing.T) {
	want := errors.New("書き込みが終わりました")
	p := packetizer{}
	calls := 0
	err := p.writeFrame([]byte{0, 0, 1, 0x67, 0x01, 0, 0, 1, 0x65, 0x02}, 0, func(*rtp.Packet) error {
		calls++
		return want
	})
	if err != want || calls != 1 {
		t.Fatalf("書き込み失敗後に送信が止まりませんでした: %v, %d 回", err, calls)
	}
}
