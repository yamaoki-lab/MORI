package h264

import (
	"bytes"
	"testing"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
)

func TestAccessUnitLimit(t *testing.T) {
	// 開始コードを含めた NAL ユニットの大きさは 1024 バイト.
	padded := func(nal []byte) []byte {
		return withStartCode(append(nal, bytes.Repeat([]byte{0xff}, 1024-len(startCode)-len(nal))...))
	}
	idr := padded(slice(nalIDRSlice, 0, 0))
	pps := []byte{0x68, 0xce, 0x80}
	sets := append(padded(sps(baseline)), padded(pps)...)
	for _, tt := range []struct {
		name  string
		first []byte
		next  []byte
	}{
		{"SEI", append(bytes.Clone(sets), padded([]byte{6, 0x80})...), padded([]byte{6, 0x80})},
		{"追加のスライス", append(bytes.Clone(sets), idr...), padded(slice(nalSlice, 5, 0))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := NewSplitter(0)
			s.Push(tt.first, 1)
			for i := 0; i < (maxAccessUnitSize-len(tt.first))/1024+1; i++ {
				if got := s.Push(tt.next, 2); len(got) != 0 {
					t.Fatal("途中のアクセスユニットが返りました")
				}
			}
			if len(s.au.Data) != maxAccessUnitSize {
				t.Fatalf("組み立て中のデータは %d バイトですが, 期待値は %d です", len(s.au.Data), maxAccessUnitSize)
			}
			s.Push(tt.next, 3)
			if len(s.au.Data) != 0 || s.hasSlice || s.hasSPS || s.hasPPS || !s.lost {
				t.Fatalf("上限を超えたアクセスユニットが捨てられませんでした (%d バイト)", len(s.au.Data))
			}
			// 捨てたスライスやフラグが, 次のフレームに残らないことを確かめる.
			s.Push(newStream(pps, slice(nalIDRSlice, 0, 0)), 4)
			got := s.Flush()
			want := newStream(pps, slice(nalIDRSlice, 0, 0))
			if tt.name == "SEI" {
				want = append(bytes.Clone(tt.next), want...)
			}
			if len(got) != 1 || !got[0].Keyframe || !got[0].Discontinuity || got[0].HasParameterSets || !bytes.Equal(got[0].Data, want) || got[0].ReceivedAt != 4 {
				t.Fatal("上限を超えた後のフレームの復帰が正しくありません")
			}
		})
	}
}

func TestAccessUnitLimitSingleNAL(t *testing.T) {
	// 開始コードを含めると上限を超える NAL ユニットを, 終端も含めて一度に渡す.
	for _, packetSize := range []int{0, maxAccessUnitSize + 1024} {
		s := NewSplitter(packetSize)
		nal := slice(nalIDRSlice, 0, 0)
		nal = append(nal, bytes.Repeat([]byte{0xff}, maxAccessUnitSize-len(nal))...)
		good := withStartCode(slice(nalIDRSlice, 0, 0))
		var got []driver.AccessUnit
		got = append(got, s.Push(append(withStartCode(nal), good...), 1)...)
		got = append(got, s.Flush()...)
		if len(got) != 1 || !got[0].Discontinuity || !bytes.Equal(got[0].Data, good) {
			t.Fatalf("packetSize = %d: 上限を超えたフレームが捨てられませんでした", packetSize)
		}
	}
}

func TestBoundaryNALTypes(t *testing.T) {
	idr := slice(nalIDRSlice, 0, 0)
	p := slice(nalSlice, 0, 1)
	for _, typ := range []byte{6, 7, 8, 9, 14, 15, 16, 17, 18, 21} {
		nal := slice(typ, 0, 0)
		if typ == nalSPS {
			nal = sps(baseline)
		}
		s := NewSplitter(0)
		got := s.Push(newStream(idr, nal, p), 1)
		got = append(got, s.Flush()...)
		first, second := withStartCode(idr), newStream(nal, p)
		if typ == 21 {
			first, second = newStream(idr, nal), withStartCode(p)
		}
		if len(got) != 2 || !bytes.Equal(got[0].Data, first) || !bytes.Equal(got[1].Data, second) {
			t.Errorf("nal_unit_type = %d: アクセスユニットの区切りが正しくありません", typ)
		}
	}
}

func TestDataPartitioning(t *testing.T) {
	for _, typ := range []byte{2, 3, 4} {
		s := NewSplitter(0)
		idr := slice(nalIDRSlice, 0, 0)
		p := slice(nalSlice, 0, 1)
		got := s.Push(newStream(idr, slice(typ, 0, 1), p), 1)
		got = append(got, s.Flush()...)
		if len(got) != 2 || !bytes.Equal(got[0].Data, withStartCode(idr)) || !bytes.Equal(got[1].Data, withStartCode(p)) || got[0].Discontinuity || !got[1].Discontinuity {
			t.Errorf("nal_unit_type = %d: データ分割されたスライスを正しく捨てられませんでした", typ)
		}
	}
}

func TestGarbageWithoutStartCode(t *testing.T) {
	for _, packetSize := range []int{0, 16} {
		s := NewSplitter(packetSize)
		p := bytes.Repeat([]byte{0xbd}, 16)
		for range 128 {
			if got := s.Push(p, 1); len(got) != 0 || len(s.buf) > 2 {
				t.Fatalf("packetSize = %d: 開始コードの無いデータが残りました (%d バイト)", packetSize, len(s.buf))
			}
		}
		idr := withStartCode(slice(nalIDRSlice, 0, 0))
		got := s.Push(idr, 2)
		got = append(got, s.Flush()...)
		if len(got) != 1 || !got[0].Discontinuity || !bytes.Equal(got[0].Data, idr) {
			t.Fatalf("packetSize = %d: 開始コードの後に復帰しませんでした", packetSize)
		}
	}
}

func TestFlushAndTrailingZeros(t *testing.T) {
	idr := withStartCode(slice(nalIDRSlice, 0, 0))
	s := NewSplitter(0)
	s.Push(idr, 10)
	s.Push([]byte{0, 0, 0}, 20)
	got := s.Flush()
	if len(got) != 1 || got[0].ReceivedAt != 10 || !bytes.Equal(got[0].Data, idr) {
		t.Fatal("Flush が返したデータまたは時刻が正しくありません")
	}
	s.Push([]byte{0xbd, 0xbd}, 30)
	s.Push(idr, 40)
	got = s.Flush()
	if len(got) != 1 || !got[0].Discontinuity || got[0].ReceivedAt != 40 || !bytes.Equal(got[0].Data, idr) {
		t.Fatal("Flush の後に開始コードの無いデータを捨てられませんでした")
	}

	s = NewSplitter(16)
	got = s.Push(append(bytes.Clone(idr), 0, 0, 0), 50)
	if len(got) != 1 || got[0].ReceivedAt != 50 || !bytes.Equal(got[0].Data, idr) {
		t.Fatal("短いパケットの末尾の 0 を取り除けませんでした")
	}
}

func TestEmptyPacketWithinNAL(t *testing.T) {
	const size = 16
	s := NewSplitter(size)
	idr := append(withStartCode(slice(nalIDRSlice, 0, 0)), bytes.Repeat([]byte{0xff}, size)...)
	for i, packet := range [][]byte{idr[:size], nil, idr[size:]} {
		got := s.Push(packet, monotime.Time(i+1))
		if i < 2 {
			if len(got) != 0 {
				t.Fatal("NAL ユニットの途中でフレームが返りました")
			}
		} else if len(got) != 1 || !bytes.Equal(got[0].Data, idr) || got[0].ReceivedAt != 3 {
			t.Fatal("空のパケットの後にフレームが正しく返りませんでした")
		}
	}
}
