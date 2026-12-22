package h264

// spsInfo は, SPS のうち, スライスヘッダの読み取りと欠落の検出に使う項目.
type spsInfo struct {
	// frameNumBits は, frame_num のビット数. 0 なら, SPS をまだ受け取っていないか, 読めなかったことを表す.
	frameNumBits uint
	// gapsAllowed は, 欠落が無くても frame_num が飛んでよい映像かどうか.
	gapsAllowed bool
}

// sliceHeader は, スライスヘッダのうち, 区切りと欠落の検出に使う項目.
type sliceHeader struct {
	// firstMB は, スライスの先頭のマクロブロックの番号. 0 なら, フレームの先頭のスライス.
	firstMB uint32
	// frameNum は, フレーム番号. SPS を読めていない時は 0.
	frameNum uint32
}

// parseSPS は, SPS から必要な項目を読む (H.264 7.3.2.1.1). 読めなければゼロ値を返す.
func parseSPS(nal []byte) spsInfo {
	r := newBitReader(nal)
	codecProfile := r.bits(8)
	r.bits(16) // constraint_set_flag と level_idc.
	r.ue()     // seq_parameter_set_id.
	switch codecProfile {
	case 66, 77, 88:
	default:
		// High 以上のプロファイルは, この後に並ぶ項目が違う. 低遅延の機体では使われないので読まない.
		return spsInfo{}
	}
	info := spsInfo{frameNumBits: uint(r.ue()) + 4}
	switch r.ue() { // pic_order_cnt_type.
	case 0:
		r.ue()
	case 1:
		r.bits(1)
		r.ue() // se(v) も, 読み飛ばすだけなら ue(v) と同じ長さ.
		r.ue()
		for n := r.ue(); n > 0 && !r.failed; n-- {
			r.ue()
		}
	}
	r.ue() // max_num_ref_frames.
	info.gapsAllowed = r.bits(1) == 1
	if r.failed || info.frameNumBits > 16 {
		return spsInfo{}
	}
	return info
}

// parseSliceHeader は, スライスヘッダの先頭の項目を読む (H.264 7.3.3). 途中で終わっていれば false を返す.
func parseSliceHeader(nal []byte, sps spsInfo) (sliceHeader, bool) {
	r := newBitReader(nal)
	h := sliceHeader{firstMB: r.ue()}
	r.ue() // slice_type.
	r.ue() // pic_parameter_set_id.
	h.frameNum = r.bits(sps.frameNumBits)
	return h, !r.failed
}

// bitReader は, NAL ユニットのヘッダの後を 1 ビットずつ読む. 終端を越えて読むと failed が true になり, 以後は 0 を返す.
type bitReader struct {
	b      []byte
	pos    uint
	zeros  int
	failed bool
}

func newBitReader(nal []byte) *bitReader {
	return &bitReader{b: nal[1:]}
}

func (r *bitReader) bit() uint32 {
	if r.pos == 0 {
		// 00 00 の後の 03 は, 開始コードと紛れないように挟まれたバイトなので飛ばす (H.264 7.4.1).
		if r.zeros >= 2 && len(r.b) > 0 && r.b[0] == 3 {
			r.b = r.b[1:]
			r.zeros = 0
		}
		if len(r.b) > 0 && r.b[0] == 0 {
			r.zeros++
		} else {
			r.zeros = 0
		}
	}
	if len(r.b) == 0 {
		r.failed = true
		return 0
	}
	v := uint32(r.b[0]>>(7-r.pos)) & 1
	if r.pos++; r.pos == 8 {
		r.pos = 0
		r.b = r.b[1:]
	}
	return v
}

func (r *bitReader) bits(n uint) uint32 {
	var v uint32
	for range n {
		v = v<<1 | r.bit()
	}
	return v
}

// ue は, 指数ゴロム符号の符号無し整数 ue(v) を読む (H.264 9.1).
func (r *bitReader) ue() uint32 {
	var n uint
	for r.bit() == 0 {
		if n++; n > 31 { // 終端を越えた時も, 0 が続くのでここへ来る.
			r.failed = true
			return 0
		}
	}
	return 1<<n - 1 + r.bits(n)
}
