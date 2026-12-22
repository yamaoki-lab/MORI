// Package h264 は, 分割されて届く H.264 の Annex-B のバイト列を, フレーム (アクセスユニット) ごとに区切る.
//
// 復号はしない. 区切りと欠落を知るために, SPS とスライスヘッダの先頭の項目だけを読む.
// 対象は, 機体が低遅延で送る, B フレームやフィールドの無い映像.
package h264

import (
	"bytes"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
)

// maxNALSize は, 1 つの NAL ユニットの大きさの上限. 開始コードが届かなくなった時に, メモリを消費し続けないようにする.
const maxNALSize = 4 << 20

// maxAccessUnitSize は, 開始コードも含めた 1 つのアクセスユニットの大きさの上限.
const maxAccessUnitSize = 4 << 20

// NAL ユニットの種類 (nal_unit_type).
const (
	nalSlice    = 1
	nalIDRSlice = 5
	nalSPS      = 7
	nalPPS      = 8
)

var startCode = []byte{0, 0, 0, 1}

// Splitter は, 届いた順に渡されたバイト列を, アクセスユニットに区切る. 並行して使ってはならない.
//
// 失われたデータは, フレームごとに増える番号 (frame_num) の飛びと, 開始コードより前に残ったバイト列で見つける.
// NAL ユニットの途中や末尾だけが失われた場合と, 2 つ目以降のスライスが丸ごと失われた場合は, 見つけられない.
// frame_num が一周する数の参照フレームが続けて失われた場合や, 番号がたまたま続くように IDR が失われた場合も見つけられない.
// IDR では frame_num が 0 に戻るので, その直前のフレームの欠落を番号から見つけることはできない.
type Splitter struct {
	// packetSize は, 送信側が NAL ユニットを分割する大きさ. 0 なら分割の仕方を仮定しない.
	packetSize int

	// buf は, まだ区切っていないバイト列. inNAL が true なら, NAL ユニットの先頭 (開始コードの直後) から始まる.
	buf   []byte
	inNAL bool
	// scanned は, buf のうち開始コードが無いと分かっている長さ.
	scanned int
	// lastAt は, buf の最後の 0 でないバイトが届いた時刻.
	lastAt monotime.Time

	// au は, 組み立て中のアクセスユニット. hasSlice は, スライスが入っているかどうか.
	au       driver.AccessUnit
	hasSlice bool
	hasSPS   bool
	hasPPS   bool
	frameNum uint32

	// multiSlice は, 1 フレームが複数のスライスに分かれた映像だと分かったかどうか.
	multiSlice bool
	// lost は, 次のフレームより前に失われたデータがあるかどうか.
	lost bool
	// started は, フレームの先頭を 1 つでも受け取ったかどうか.
	started bool
	// sps は, 最後に受け取った SPS. frame_num を読むのに使う.
	sps spsInfo
	// refFrameNum は, 最後に受け取った参照フレームの frame_num.
	refFrameNum uint32

	out []driver.AccessUnit
}

// NewSplitter は, Splitter を作る.
//
// packetSize には, 送信側が NAL ユニットを決まった大きさのパケットに分けて送る時に, その大きさを渡す.
// それより短いパケットを NAL ユニットの終わりとみなし, 次のフレームを待たずにアクセスユニットを返せる.
// 実際より大きい値を渡すと, どの NAL ユニットも最初のパケットで切れてしまう.
// 1 フレームが複数のスライスに分かれていると分かった後と, 分け方が分からず 0 を渡した時は,
// 次のフレームの最初の NAL ユニットが届き終えるまで待って返す.
func NewSplitter(packetSize int) *Splitter {
	return &Splitter{packetSize: packetSize}
}

// Push は, 時刻 at に届いた packet を加え, 区切り終えたアクセスユニットを返す. packet は, 戻った後に書き換えてもよい.
// アクセスユニットの各 NAL ユニットの前には, 届いた時の開始コードの長さに関わらず 4 バイトの開始コードを置く.
func (s *Splitter) Push(packet []byte, at monotime.Time) []driver.AccessUnit {
	s.out = nil
	if len(packet) == 0 {
		return nil
	}
	// 前の Push までに届いていた長さ. NAL ユニットの最後のバイトがいつ届いたかを知るのに使う.
	old := len(s.buf)
	s.buf = append(s.buf, packet...)
	for {
		i := bytes.Index(s.buf[s.scanned:], startCode[1:])
		if i < 0 {
			break
		}
		i += s.scanned
		nal := bytes.TrimRight(s.buf[:i], "\x00")
		nalAt := at
		if len(nal) <= old {
			nalAt = s.lastAt
		}
		s.endNAL(nal, nalAt)
		s.buf = s.buf[i+3:]
		old = 0 // 前の Push までに末尾まで届いていた開始コードは, もう見つけてある.
		s.inNAL = true
		s.scanned = 0
	}
	// 末尾の 0 は, 次の開始コードの一部かもしれないので, NAL ユニットが届いた時刻には数えない.
	if len(bytes.TrimLeft(s.buf[old:], "\x00")) > 0 {
		s.lastAt = at
	}
	// 開始コードがパケットをまたぐことがあるので, 末尾の 2 バイトは次も調べる.
	s.scanned = max(0, len(s.buf)-2)

	switch {
	case !s.inNAL:
		// 開始コードがまだ無い. またがる分だけを残し, それより前を捨てる.
		s.dropGarbage(s.buf[:s.scanned])
		s.buf = s.buf[s.scanned:]
		s.scanned = 0
	case len(packet) < s.packetSize:
		s.endNAL(bytes.TrimRight(s.buf, "\x00"), at)
		s.leaveNAL()
		if !s.multiSlice {
			s.endAccessUnit()
		}
	case len(s.buf) > maxNALSize:
		s.lost = true
		s.leaveNAL()
	}
	return s.out
}

// Flush は, 届いたバイト列が終わった時に, 残りをアクセスユニットとして返す. 呼んだ後も, 続けて Push を呼べる.
func (s *Splitter) Flush() []driver.AccessUnit {
	s.out = nil
	s.endNAL(bytes.TrimRight(s.buf, "\x00"), s.lastAt)
	s.leaveNAL()
	s.endAccessUnit()
	return s.out
}

// leaveNAL は, 残りのバイト列を捨て, 次の開始コードを待つ.
func (s *Splitter) leaveNAL() {
	s.buf = s.buf[:0]
	s.scanned = 0
	s.inNAL = false
}

// dropGarbage は, NAL ユニットの外のバイト列を捨てる. 0 でないバイトがあれば, 先頭が失われた NAL ユニットの残りとみなす.
func (s *Splitter) dropGarbage(b []byte) {
	if len(bytes.Trim(b, "\x00")) > 0 {
		s.lost = true
	}
}

// endNAL は, 末尾まで届いた NAL ユニットを, 組み立て中のアクセスユニットに加える.
// NAL ユニットの外のバイト列であれば捨てる.
func (s *Splitter) endNAL(nal []byte, at monotime.Time) {
	if !s.inNAL {
		s.dropGarbage(nal)
		return
	}
	if len(nal) == 0 {
		return
	}
	typ := nal[0] & 0x1f
	switch typ {
	case nalSlice, nalIDRSlice:
		s.addSlice(nal, at)
		return
	case 2, 3, 4:
		// データ分割されたスライス. 対象の映像には無いので, 読めないデータとして扱う.
		s.lost = true
		return
	case 6, nalSPS, nalPPS, 9, 14, 15, 16, 17, 18:
		// スライスの後にこれらが来たら, 次のアクセスユニットが始まっている (H.264 7.4.1.2.3).
		s.endAccessUnit()
	}
	switch typ {
	case nalSPS:
		s.hasSPS = true
		s.sps = parseSPS(nal)
	case nalPPS:
		s.hasPPS = true
	}
	s.append(nal, at)
}

// addSlice は, スライスを加える. 読めないか, フレームの先頭が失われていれば捨てる.
func (s *Splitter) addSlice(nal []byte, at monotime.Time) {
	h, ok := parseSliceHeader(nal, s.sps)
	if !ok {
		s.lost = true
		return
	}
	if h.firstMB != 0 {
		s.multiSlice = true
		if !s.hasSlice || h.frameNum != s.frameNum {
			// このフレームの先頭のスライスが無い.
			s.lost = true
			return
		}
		s.append(nal, at)
		return
	}

	s.endAccessUnit()
	idr := nal[0]&0x1f == nalIDRSlice
	s.au.Keyframe = idr
	s.au.Discontinuity = s.lost || (!s.started && !idr) || (!idr && s.skipped(h.frameNum))
	s.started = true
	s.lost = false
	s.hasSlice = true
	s.frameNum = h.frameNum
	if nal[0]&0x60 != 0 {
		s.refFrameNum = h.frameNum
	}
	s.append(nal, at)
}

// skipped は, 最後の参照フレームと frameNum の間に, 受け取っていない参照フレームがあるかどうかを返す.
func (s *Splitter) skipped(frameNum uint32) bool {
	// SPS を読めていない時は, 両辺とも 0 になるので false を返す.
	return !s.sps.gapsAllowed && frameNum != (s.refFrameNum+1)&(1<<s.sps.frameNumBits-1)
}

func (s *Splitter) append(nal []byte, at monotime.Time) {
	if len(nal) > maxAccessUnitSize-len(s.au.Data)-len(startCode) {
		// 先頭のスライスを含めて捨て, 次のフレームに欠落を伝える.
		s.resetAccessUnit()
		s.lost = true
		return
	}
	s.au.Data = append(append(s.au.Data, startCode...), nal...)
	s.au.ReceivedAt = at
}

// endAccessUnit は, 組み立て中のアクセスユニットを返す一覧に加える. スライスが無ければ, 捨てずに次のフレームに付ける.
func (s *Splitter) endAccessUnit() {
	if !s.hasSlice {
		return
	}
	s.au.HasParameterSets = s.hasSPS && s.hasPPS
	s.out = append(s.out, s.au)
	s.resetAccessUnit()
}

func (s *Splitter) resetAccessUnit() {
	s.au = driver.AccessUnit{}
	s.hasSlice, s.hasSPS, s.hasPPS = false, false, false
}
