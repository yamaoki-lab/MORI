package h264

// sliceHeader は, スライスヘッダのうち, 区切りに使う項目.
type sliceHeader struct {
	// firstMB は, スライスの先頭のマクロブロックの番号. 0 なら, フレームの先頭のスライス.
	firstMB uint32
}

// parseSliceHeader は, スライスヘッダの先頭の項目を読む (H.264 7.3.3). 途中で終わっていれば false を返す.
func parseSliceHeader(nal []byte) (sliceHeader, bool) {
	r := newBitReader(nal)
	h := sliceHeader{firstMB: r.ue()}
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
