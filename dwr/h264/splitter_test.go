package h264

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
)

// testdata の映像は, どちらも x264 で作った 30 フレームのテストパターンで, 10 フレームごとに SPS, PPS, IDR がある.
//   - single_slice.h264: 1 フレームが 1 つのスライス
//   - three_slices.h264: 1 フレームが 3 つのスライス
const (
	testFrames      = 30
	testKeyInterval = 10
)

func readStream(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// splitNALs は, 映像全体を NAL ユニットに分け, それぞれに 4 バイトの開始コードを付けて返す.
func splitNALs(stream []byte) [][]byte {
	var nals [][]byte
	for _, n := range bytes.Split(stream, []byte{0, 0, 1})[1:] {
		nals = append(nals, withStartCode(bytes.TrimRight(n, "\x00")))
	}
	return nals
}

func withStartCode(nal []byte) []byte {
	return append([]byte{0, 0, 0, 1}, nal...)
}

// datagrams は, NAL ユニットを Tello のように size バイトごとのパケットに分ける.
func datagrams(nal []byte, size int) [][]byte {
	var ps [][]byte
	for len(nal) > size {
		ps = append(ps, nal[:size])
		nal = nal[size:]
	}
	return append(ps, nal)
}

func isSlice(nal []byte) bool {
	typ := nal[4] & 0x1f
	return typ == nalSlice || typ == nalIDRSlice
}

func joinData(aus []driver.AccessUnit) []byte {
	var b []byte
	for _, au := range aus {
		b = append(b, au.Data...)
	}
	return b
}

func checkFlags(t *testing.T, aus []driver.AccessUnit) {
	t.Helper()
	if len(aus) != testFrames {
		t.Fatalf("got %d access units, want %d", len(aus), testFrames)
	}
	for i, au := range aus {
		key := i%testKeyInterval == 0
		if au.Keyframe != key || au.HasParameterSets != key || au.Discontinuity {
			t.Errorf("access unit %d: Keyframe = %v, HasParameterSets = %v, Discontinuity = %v, want %v, %v, false",
				i, au.Keyframe, au.HasParameterSets, au.Discontinuity, key, key)
		}
	}
}

// TestSplitAnyChunks は, バイト列がどこで切れて届いても, 同じアクセスユニットに区切ることを確かめる.
func TestSplitAnyChunks(t *testing.T) {
	for _, name := range []string{"single_slice.h264", "three_slices.h264"} {
		stream := readStream(t, name)
		for _, size := range []int{1, 2, 3, 7, 1460, len(stream)} {
			s := NewSplitter(0)
			var aus []driver.AccessUnit
			for _, p := range datagrams(stream, size) {
				p = bytes.Clone(p)
				aus = append(aus, s.Push(p, 0)...)
				clear(p) // 渡した後に書き換えても, 影響しないことを確かめる.
			}
			aus = append(aus, s.Flush()...)
			checkFlags(t, aus)
			if want := bytes.Join(splitNALs(stream), nil); !bytes.Equal(joinData(aus), want) {
				t.Errorf("%s in chunks of %d bytes: the data changed", name, size)
			}
		}
	}
}

// TestSplitWithoutDelay は, パケットの大きさが分かっていれば, 次のフレームを待たずに返すことを確かめる.
func TestSplitWithoutDelay(t *testing.T) {
	const size = 300
	s := NewSplitter(size)
	var aus []driver.AccessUnit
	at := monotime.Time(0)
	for _, nal := range splitNALs(readStream(t, "single_slice.h264")) {
		ps := datagrams(nal, size)
		if len(ps[len(ps)-1]) == size {
			t.Fatal("a NAL unit ends with a full packet, so pick another size")
		}
		for i, p := range ps {
			at++
			got := s.Push(p, at)
			want := 0
			if isSlice(nal) && i == len(ps)-1 {
				want = 1
			}
			if len(got) != want {
				t.Fatalf("at packet %d: got %d access units, want %d", at, len(got), want)
			}
			if want == 1 && got[0].ReceivedAt != at {
				t.Errorf("ReceivedAt = %d, want %d", got[0].ReceivedAt, at)
			}
			aus = append(aus, got...)
		}
	}
	checkFlags(t, aus)
	if rest := s.Flush(); len(rest) != 0 {
		t.Errorf("Flush returned %d access units, want 0", len(rest))
	}
}

// TestReceivedAtWaiting は, 次のフレームを待って返す時も, 時刻がそのフレームの最後のバイトのものであることを確かめる.
func TestReceivedAtWaiting(t *testing.T) {
	s := NewSplitter(0)
	stream := newStream(sps(baseline))
	frame := func(n uint32) []byte { return withStartCode(slice(nalSlice, 0, n)) }
	s.Push(append(stream, withStartCode(slice(nalIDRSlice, 0, 0))...), 10)
	if got := s.Push(append(frame(1), frame(2)...), 20); len(got) != 1 || got[0].ReceivedAt != 10 {
		t.Errorf("got %+v, want one access unit received at 10", got)
	}
	// 次の開始コードの 0 だけが先に届いても, 時刻は変わらない.
	if got := s.Push([]byte{0, 0}, 30); len(got) != 0 {
		t.Errorf("got %d access units after zeros only, want 0", len(got))
	}
	if got := s.Push([]byte{0, 1, 0x41}, 40); len(got) != 1 || got[0].ReceivedAt != 20 {
		t.Errorf("got %+v, want one access unit received at 20", got)
	}
	if got := s.Flush(); len(got) != 1 || got[0].ReceivedAt != 20 {
		t.Errorf("got %+v, want one access unit received at 20", got)
	}
}

// TestMultipleSlicesWithPacketSize は, 1 フレームが複数のスライスに分かれていたら, 途中で返すのをやめることを確かめる.
func TestMultipleSlicesWithPacketSize(t *testing.T) {
	const size = 1460
	s := NewSplitter(size)
	nals := splitNALs(readStream(t, "three_slices.h264"))
	var aus []driver.AccessUnit
	for _, nal := range nals {
		for _, p := range datagrams(nal, size) {
			aus = append(aus, s.Push(p, 0)...)
		}
	}
	aus = append(aus, s.Flush()...)
	if len(aus) != testFrames {
		t.Fatalf("got %d access units, want %d", len(aus), testFrames)
	}
	// 最初のフレームは, 2 つ目のスライスが届く前に返るので壊れる. 次のフレームでそれを伝える.
	for i, au := range aus {
		wantSlices, wantLost := 3, i == 1
		if i == 0 {
			wantSlices = 1
		}
		n := 0
		for _, nal := range splitNALs(au.Data) {
			if isSlice(nal) {
				n++
			}
		}
		if n != wantSlices || au.Discontinuity != wantLost {
			t.Errorf("access unit %d: %d slices, Discontinuity = %v, want %d, %v", i, n, au.Discontinuity, wantSlices, wantLost)
		}
	}
}

// TestLoss は, パケットが失われた時に, 次に届いたフレームだけに Discontinuity が付くことを確かめる.
func TestLoss(t *testing.T) {
	const size = 100
	stream := readStream(t, "single_slice.h264")
	// フレームごとのパケットの列. SPS と PPS は, 次のフレームに含める.
	var frames [][][]byte
	var pending [][]byte
	for _, nal := range splitNALs(stream) {
		pending = append(pending, datagrams(nal, size)...)
		if isSlice(nal) {
			frames = append(frames, pending)
			pending = nil
		}
	}
	const lost = 4
	if len(frames[lost]) < 3 {
		t.Fatalf("frame %d has only %d packets", lost, len(frames[lost]))
	}

	tests := []struct {
		name string
		drop func(frame [][]byte) [][]byte
	}{
		{"whole frame", func([][]byte) [][]byte { return nil }},
		{"first packet", func(f [][]byte) [][]byte { return f[1:] }},
		{"all but the last packet", func(f [][]byte) [][]byte { return f[len(f)-1:] }},
	}
	for _, packetSize := range []int{0, size} {
		for _, tt := range tests {
			if packetSize == 0 && tt.name != "whole frame" {
				continue // 残ったパケットが前のフレームに付き, 区切れない.
			}
			s := NewSplitter(packetSize)
			var aus []driver.AccessUnit
			for i, f := range frames {
				if i == lost {
					f = tt.drop(f)
				}
				for _, p := range f {
					aus = append(aus, s.Push(p, 0)...)
				}
			}
			aus = append(aus, s.Flush()...)
			if len(aus) != testFrames-1 {
				t.Errorf("%s, packet size %d: got %d access units, want %d", tt.name, packetSize, len(aus), testFrames-1)
				continue
			}
			for i, au := range aus {
				if want := i == lost; au.Discontinuity != want {
					t.Errorf("%s, packet size %d: access unit %d: Discontinuity = %v, want %v", tt.name, packetSize, i, au.Discontinuity, want)
				}
			}
		}
	}
}

// TestLostPacketPrefix は, 開始コードだけが失われたパケットの残りから欠落を見つけることを確かめる.
func TestLostPacketPrefix(t *testing.T) {
	const size = 32
	for _, garbage := range [][][]byte{
		{{0xbd}},
		{{0xbd, 0, 0}},
		{bytes.Repeat([]byte{0xbd}, size), {0xbd, 0, 0}},
	} {
		s := NewSplitter(size)
		s.Push(withStartCode(sps(baseline)), 1)
		idr := s.Push(withStartCode(slice(nalIDRSlice, 0, 0)), 2)
		if len(idr) != 1 || idr[0].Discontinuity {
			t.Fatal("先頭の IDR に誤った印が付きました")
		}
		for _, packet := range garbage {
			if got := s.Push(packet, 3); len(got) != 0 {
				t.Fatal("開始コードの無いパケットからフレームが返りました")
			}
		}
		for i := uint32(1); i <= 2; i++ {
			frame := withStartCode(slice(nalSlice, 0, i))
			got := s.Push(frame, monotime.Time(3+i))
			if len(got) != 1 || got[0].Discontinuity != (i == 1) || !bytes.Equal(got[0].Data, frame) {
				t.Errorf("残ったデータ %x, frame_num = %d: 欠落の印またはフレームのデータが正しくありません", garbage, i)
			}
		}
	}
}

// TestFrameNum は, frame_num の飛びだけから欠落を見つけることを, 作成した NAL ユニットで確かめる.
func TestFrameNum(t *testing.T) {
	idr := slice(nalIDRSlice, 0, 0)
	p := func(n uint32) []byte { return slice(nalSlice, 0, n) }
	nonRef := func(n uint32) []byte {
		b := p(n)
		b[0] &^= 0x60
		return b
	}
	tests := []struct {
		name string
		nals [][]byte
		want string // アクセスユニットごとに, Discontinuity なら x, そうでなければ '.'.
	}{
		{"in order", [][]byte{sps(baseline), idr, p(1), p(2), p(3)}, "...."},
		{"skipped", [][]byte{sps(baseline), idr, p(1), p(3), p(4)}, "..x."},
		{"Main codec profile", [][]byte{sps("01001101" + baseline[8:]), idr, p(1), p(3)}, "..x"},
		{"Extended codec profile", [][]byte{sps("01011000" + baseline[8:]), idr, p(1), p(3)}, "..x"},
		{"skipped at wrap", [][]byte{sps(baseline), idr, p(14), p(0), p(1)}, ".xx."},
		{"repeated reference frame", [][]byte{sps(baseline), idr, p(1), p(1), p(2)}, "..x."},
		{"nal_ref_idc = 1", [][]byte{sps(baseline), idr, append([]byte{0x21}, p(1)[1:]...), p(2)}, "..."},
		{"cut frame_num", [][]byte{sps(baseline), idr, p(1)[:2], p(1), p(2)}, ".x."},
		{"wraps around", [][]byte{sps(baseline), idr, p(1), p(2), p(3), p(4), p(5), p(6), p(7), p(8), p(9), p(10), p(11), p(12), p(13), p(14), p(15), p(0), p(1)}, strings.Repeat(".", 18)},
		{"non-reference frames", [][]byte{sps(baseline), idr, nonRef(1), nonRef(1), p(1), p(2)}, "....."},
		{"new IDR", [][]byte{sps(baseline), idr, p(1), p(2), idr, p(1)}, "....."},
		{"POC type 0", [][]byte{sps(pocType0 + "0"), idr, p(1), p(3)}, "..x"},
		{"POC type 0, gaps allowed", [][]byte{sps(pocType0 + "1"), idr, p(1), p(3)}, "..."},
		{"POC type 1", [][]byte{sps(pocType1 + "0"), idr, p(1), p(3)}, "..x"},
		{"POC type 1, gaps allowed", [][]byte{sps(pocType1 + "1"), idr, p(1), p(3)}, "..."},
		{"gaps allowed", [][]byte{sps(gapsAllowed), idr, p(1), p(3)}, "..."},
		{"no SPS", [][]byte{idr, p(1), p(3)}, "..."},
		{"High codec profile", [][]byte{sps("01100100" + baseline[8:]), idr, p(1), p(3)}, "..."},
		{"joined at a P frame", [][]byte{p(5), p(6)}, "x."},
		{"rest of a slice", [][]byte{sps(baseline), idr, slice(nalSlice, 5, 2), p(1), p(2)}, ".x."},
		{"data partitioning", [][]byte{sps(baseline), idr, {0x42, 0x80}, p(1)}, ".x"},
		{"cut slice header", [][]byte{sps(baseline), idr, {0x41}, p(1)}, ".x"},
	}
	for _, tt := range tests {
		s := NewSplitter(0)
		var aus []driver.AccessUnit
		for _, nal := range tt.nals {
			aus = append(aus, s.Push(withStartCode(nal), 0)...)
		}
		aus = append(aus, s.Flush()...)
		var got strings.Builder
		for _, au := range aus {
			got.WriteByte(map[bool]byte{true: 'x', false: '.'}[au.Discontinuity])
		}
		if got.String() != tt.want {
			t.Errorf("%s: Discontinuity = %q, want %q", tt.name, got.String(), tt.want)
		}
	}
}

// TestSkipsUnreadable は, 区切れないものや読めないものを捨て, その後のフレームは返すことを確かめる.
func TestSkipsUnreadable(t *testing.T) {
	idr := withStartCode(slice(nalIDRSlice, 0, 0))
	for _, tt := range []struct {
		name  string
		input []byte
	}{
		{"bytes before the first start code", []byte{0x12, 0x34, 0x56}},
		{"data partitioning", withStartCode([]byte{0x42, 0x80})},
		{"cut slice header", withStartCode([]byte{0x41})},
		{"rest of a frame", withStartCode(slice(nalSlice, 5, 0))},
	} {
		s := NewSplitter(0)
		s.Push(tt.input, 0)
		s.Push(idr, 0)
		got := s.Flush()
		if len(got) != 1 || !got[0].Keyframe || !got[0].Discontinuity || !bytes.Equal(got[0].Data, idr) {
			t.Errorf("%s: got %+v, want only the IDR after a discontinuity", tt.name, got)
		}
	}
}

// TestEndlessNAL は, 開始コードが届かなくなっても, バイト列を溜め続けないことを確かめる.
func TestEndlessNAL(t *testing.T) {
	s := NewSplitter(0)
	s.Push(withStartCode(slice(nalIDRSlice, 0, 0)), 0)
	s.Push(bytes.Repeat([]byte{0xff}, maxNALSize), 0)
	if len(s.buf) > 2 {
		t.Errorf("%d bytes are still buffered", len(s.buf))
	}
	s.Push(withStartCode(slice(nalIDRSlice, 0, 0)), 0)
	if got := s.Flush(); len(got) != 1 || !got[0].Discontinuity {
		t.Errorf("got %d access units, want one after a discontinuity", len(got))
	}
}

// TestHasParameterSets は, SPS と PPS の両方がある時だけ HasParameterSets が付くことを確かめる.
func TestHasParameterSets(t *testing.T) {
	pps := []byte{0x60 | nalPPS, 0xce, 0x38, 0x80}
	idr := slice(nalIDRSlice, 0, 0)
	for _, tt := range []struct {
		name string
		nals [][]byte
		want bool
	}{
		{"both", [][]byte{sps(baseline), pps, idr}, true},
		{"SPS only", [][]byte{sps(baseline), idr}, false},
		{"PPS only", [][]byte{pps, idr}, false},
	} {
		s := NewSplitter(0)
		s.Push(newStream(tt.nals...), 0)
		if got := s.Flush(); len(got) != 1 || got[0].HasParameterSets != tt.want {
			t.Errorf("%s: got %+v, want one access unit with HasParameterSets = %v", tt.name, got, tt.want)
		}
	}
}

func TestParseSPS(t *testing.T) {
	for _, tt := range []struct {
		name string
		nal  []byte
		want spsInfo
	}{
		{"Baseline", sps(baseline), spsInfo{frameNumBits: 4}},
		{"16 bits", sps("01000010" + "0000000000011110" + "1" + ue(12) + "011" + "010" + "0"), spsInfo{frameNumBits: 16}},
		{"too many bits", sps("01000010" + "0000000000011110" + "1" + ue(13) + "011" + "010" + "0"), spsInfo{}},
		{"cut", sps(baseline)[:4], spsInfo{}},
		// 00 00 の後に 03 が挟まる.
		{"escaped", sps("01000010" + "0000000000000000" + ue(63) + ue(2) + "011" + "010" + "1"), spsInfo{frameNumBits: 6, gapsAllowed: true}},
	} {
		if got := parseSPS(tt.nal); got != tt.want {
			t.Errorf("%s: parseSPS(%x) = %+v, want %+v", tt.name, tt.nal, got, tt.want)
		}
	}
}

func TestParseSPSHugePOCCycle(t *testing.T) {
	// num_ref_frames_in_pic_order_cnt_cycle の値だけが大きく, offset_for_ref_frame が無い.
	nal := sps("01000010" + "0000000000011110" + "1" + "1" + "010" + "0" + "1" + "1" + ue(1<<30))
	done := make(chan spsInfo, 1)
	go func() {
		done <- parseSPS(nal)
	}()
	select {
	case got := <-done:
		if got != (spsInfo{}) {
			t.Fatalf("壊れた SPS を読めてしまいました: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("壊れた SPS の読み取りが終わりません")
	}
}

func TestParseSliceHeaderFrameNum(t *testing.T) {
	nal := slice(nalSlice, 0, 13)
	info := spsInfo{frameNumBits: 4}
	if got, ok := parseSliceHeader(nal, info); !ok || got.firstMB != 0 || got.frameNum != 13 {
		t.Fatalf("スライスヘッダの内容が正しくありません: %+v, %v", got, ok)
	}
	if _, ok := parseSliceHeader(nal[:2], info); ok {
		t.Fatal("frame_num の途中で切れたスライスヘッダを読めてしまいました")
	}
}

func TestParseSliceHeader(t *testing.T) {
	for _, tt := range []struct {
		name string
		nal  []byte
		want uint32
		ok   bool
	}{
		{"first slice", slice(nalSlice, 0, 0), 0, true},
		{"later slice", slice(nalSlice, 400, 0), 400, true},
		// 00 00 の後に 03 が挟まる.
		{"escaped", slice(nalSlice, 1<<23-1, 0), 1<<23 - 1, true},
		{"cut", slice(nalSlice, 400, 0)[:3], 0, false},
		{"too many zeros", append(append([]byte{0x41}, bytes.Repeat([]byte{0, 0, 3}, 4)...), 0xff, 0xff, 0xff), 0, false},
	} {
		h, ok := parseSliceHeader(tt.nal, spsInfo{})
		if ok != tt.ok || ok && h.firstMB != tt.want {
			t.Errorf("%s: parseSliceHeader(%x) = %+v, %v, want firstMB %d, %v", tt.name, tt.nal, h, ok, tt.want, tt.ok)
		}
	}
}

// FuzzSplitter は, どんなバイト列でも panic せず, 返したアクセスユニットが空でなく, スライスを含むことを確かめる.
func FuzzSplitter(f *testing.F) {
	f.Add(readStream(f, "single_slice.h264")[:2000], uint16(0), uint16(100))
	f.Add(readStream(f, "three_slices.h264")[:2000], uint16(300), uint16(300))
	f.Add([]byte{0, 0, 1, 0x67, 66, 0, 0, 1, 0x65, 0, 0, 3, 0, 0, 1}, uint16(4), uint16(3))
	f.Fuzz(func(t *testing.T, b []byte, packetSize, chunk uint16) {
		s := NewSplitter(int(packetSize))
		var aus []driver.AccessUnit
		for _, p := range datagrams(b, int(chunk)+1) {
			aus = append(aus, s.Push(p, 0)...)
		}
		aus = append(aus, s.Flush()...)
		for _, au := range aus {
			n := 0
			for _, nal := range splitNALs(au.Data) {
				if isSlice(nal) {
					n++
				}
			}
			if n == 0 {
				t.Errorf("access unit %x has no slice", au.Data)
			}
		}
	})
}

// SPS の内容. frame_num は 4 ビット.
const (
	//          codec profile  制約と level       id  log2  POC       refs
	baseline    = "01000010" + "0000000000011110" + "1" + "1" + "011" + "010" + "0"
	gapsAllowed = "01000010" + "0000000000011110" + "1" + "1" + "011" + "010" + "1"
	// gaps_in_frame_num_value_allowed_flag の手前まで. pocType1 には, offset_for_ref_frame が 2 つある.
	pocType0 = "01000010" + "0000000000011110" + "1" + "1" + "1" + "00100" + "010"
	pocType1 = "01000010" + "0000000000011110" + "1" + "1" + "010" + "0" + "1" + "1" + "011" + "00100" + "00101" + "010"
)

func newStream(nals ...[]byte) []byte {
	var b []byte
	for _, n := range nals {
		b = append(b, withStartCode(n)...)
	}
	return b
}

func sps(content string) []byte {
	return append([]byte{0x60 | nalSPS}, packBits(content)...)
}

// slice は, frame_num が 4 ビットのスライスを作る.
func slice(typ byte, firstMB, frameNum uint32) []byte {
	num := ""
	for i := 3; i >= 0; i-- {
		num += string('0' + rune(frameNum>>i&1))
	}
	return append([]byte{0x60 | typ}, packBits(ue(firstMB)+ue(5)+ue(0)+num)...)
}

// ue は, 指数ゴロム符号を 0 と 1 の文字列で返す.
func ue(v uint32) string {
	code := ""
	for v++; v > 0; v >>= 1 {
		code = string('0'+rune(v&1)) + code
	}
	return strings.Repeat("0", len(code)-1) + code
}

// packBits は, 0 と 1 の文字列を, 末尾に 1 と 0 のパディングを付けてバイト列にし, 開始コードと紛れる並びに 03 を挟む.
func packBits(bits string) []byte {
	bits += "1"
	for len(bits)%8 != 0 {
		bits += "0"
	}
	var out []byte
	zeros := 0
	for ; bits != ""; bits = bits[8:] {
		var v byte
		for _, c := range bits[:8] {
			v = v<<1 | byte(c-'0')
		}
		if zeros >= 2 && v <= 3 {
			out = append(out, 3)
			zeros = 0
		}
		if v == 0 {
			zeros++
		} else {
			zeros = 0
		}
		out = append(out, v)
	}
	return out
}
