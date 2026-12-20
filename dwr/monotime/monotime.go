// Package monotime は, dwr のプロセスで共通の単調時計を提供する.
//
// dwr が扱う全てのサンプル (映像のフレーム, テレメトリ等) には, この時計の値だけを付ける.
// 単調時計は OS の時計合わせで飛んだり戻ったりしないので, 同じプロセスの複数の機体のサンプルをそのまま比べられる.
// 人間が読む日時は, 録画やセッションの開始時に NowPair で (単調時計, 壁時計) の組を 1 回取り, そこから換算する.
package monotime

import "time"

// origin は, 単調時計の起点. 値そのものに意味は無く, 差だけが意味を持つ.
var origin = time.Now()

// Time は, 単調時計の値 (起点からのナノ秒).
type Time int64

// Pair は, 同じ瞬間の単調時計と壁時計の組.
type Pair struct {
	Mono Time
	// Wall は, 単調時計の読みを含まない壁時計の時刻.
	Wall time.Time
}

// Now は, 現在の単調時計の値を返す.
func Now() Time {
	return Time(time.Since(origin))
}

// NowPair は, 現在の単調時計と壁時計の組を返す. 2 つは同じ時刻の読みから作るので, ずれない.
func NowPair() Pair {
	t := time.Now()
	return Pair{
		Mono: Time(t.Sub(origin)),
		Wall: t.Round(0),
	}
}

// WallAt は, 組 p を起点として, 単調時計の値 t に当たる壁時計の時刻を返す.
// 録画の途中で OS の時計が合わせられても, 結果は飛ばない.
func (p Pair) WallAt(t Time) time.Time {
	return p.Wall.Add(time.Duration(t - p.Mono))
}
