// Package driver は, ドローンドライバ (1 機体分の通信の実体) とドローンサービスの間の決まりを定める.
//
// 実機 (Tello EDU), 仮想機, および過去ログのリプレイ機は, どれもこのインタフェースを実装する.
// サービスはドライバの種類を区別せず, 同じ調停と RC の送出ループを通す.
// 録画, 配信, フレーム番号の割り当ては, ドライバではなくサービスが行う. ドライバはフレームとテレメトリを Sink へ渡すことに徹する.
package driver

import (
	"context"
	"errors"

	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
)

// ErrNotSent は, 命令を機体に送っていないことが確実な時のエラー. 元のエラーも包んで返す.
var ErrNotSent = errors.New("driver: 命令を送っていません")

// Driver は, 1 機体分の通信の実体. 1 つの Driver は 1 機体だけを扱う.
// 命令は並行して呼ばれてもよい. 応答を待つ命令は, 送信直前に ctx が終了していれば送らず, 応答待ちの間に ctx が終了したら待つのをやめる.
type Driver interface {
	// Cameras は, この機体のカメラを返す. 返す内容は, Driver を作った後は変わらない.
	Cameras() []Camera

	// Start は, 機体とつながり, 映像とテレメトリを sink へ渡し始める. 機体が操作を受け付けられる状態になったら戻る.
	// 渡し始めた後は, Stop まで ctx に関係なく続ける. ctx は, つながるまでの待ちを打ち切るためだけに使う.
	Start(ctx context.Context, sink Sink) error
	// Stop は, 全ての goroutine の終了とソケットの解放を待ってから戻る. 戻った後は sink を呼ばない.
	// Start が失敗した後や, 2 回目以降に呼んでもよい.
	Stop() error

	// Takeoff は, 離陸を命じる. 機体が動作を終えるまで応答を待つことがある.
	// 未接続や送信前の取り消しなどで命令が送られなかった時は ErrNotSent を返す.
	Takeoff(ctx context.Context) error
	// Land は, 着陸を命じる. 機体が動作を終えるまで応答を待つことがあるが, 他の命令の後ろには並ばない.
	Land(ctx context.Context) error
	// Emergency は, モーターを即座に止める. 応答を待つ他の命令の後ろには並ばない.
	Emergency() error
	// SendRC は, 操縦量を 1 回送る. 応答を待たずにすぐ戻る. 送る間隔, 再送, および期限切れの扱いはサービスが決める.
	SendRC(rc RC) error
}

// Sink は, ドライバから映像, テレメトリ, およびつながりの状態を受け取る. サービスが実装する.
// ドライバは受信などの goroutine から呼ぶので, どのメソッドも待たずにすぐ戻る. 並行して呼ばれてもよい.
// Stop や応答を待つ命令は, Sink の中から直接呼ばず, 別の goroutine から呼ぶ.
type Sink interface {
	// VideoAccessUnit は, ID が camera のカメラ映像の 1 フレームを受け取る. au.Data は, 呼び出しの後に書き換えない.
	VideoAccessUnit(camera string, au AccessUnit)
	// Telemetry は, 機体が送ってきたままの状態を 1 回分受け取る. t は, 呼び出しの後に書き換えない.
	// 統一した項目と単位への変換はサービスが telemetry パッケージで行う. ドライバは, payload の形式ごとの変換関数を telemetry パッケージに用意する.
	Telemetry(t *dronev1alpha1.RawTelemetry)
	// Link は, 機体とのつながりの状態が変わった時に呼ばれる.
	Link(state LinkState)
}

// VideoStatusSink は, 映像の送信開始に関する状態も受け取る Sink の任意の拡張.
// VideoReady は, 映像の送信開始に機体が応答したかを知らせる. 実際の映像の受信は VideoAccessUnit で分かる.
// Sink と同じく, 待たずにすぐ戻る必要がある.
type VideoStatusSink interface {
	VideoReady(camera string, ready bool)
}

// Camera は, 機体のカメラ 1 本.
type Camera struct {
	// ID は, 映像のトピック /drones/<id>/camera/<cam_id> の cam_id になる.
	ID string
	// Codec は, このカメラの映像の形式.
	Codec dronev1alpha1.VideoCodec
}

// AccessUnit は, 映像の 1 フレーム (アクセスユニット 1 つ). フレーム番号はサービスが付ける.
type AccessUnit struct {
	// ReceivedAt は, ドライバがこのフレームを受け取り終えた時刻.
	ReceivedAt monotime.Time
	// Keyframe は, 他のフレームを参照せず, このフレームから復号を始められるかどうか.
	Keyframe bool
	// HasParameterSets は, 復号に必要な設定 (H.264 では SPS と PPS の両方) を含むかどうか.
	HasParameterSets bool
	// Discontinuity は, このフレームの直前に失われたデータがあるかどうか.
	Discontinuity bool
	// Data は, 映像のバイト列. 並べ方は Camera.Codec で決まる.
	Data []byte
}

// LinkState は, 機体とのつながりの状態.
type LinkState int

const (
	// LinkUp は, 機体から状態が届いていることを表す.
	LinkUp LinkState = iota + 1
	// LinkLost は, 機体からの状態が一定時間途絶えたことを表す.
	LinkLost
	// LinkClosed は, 機体の制御が終わり, 機体が自身の安全動作で止まる状態を表す.
	// 操縦を再開するには Stop で古い通信を片付け, Start からつなぎ直す.
	LinkClosed
)

// String は, 状態の名前を返す.
func (s LinkState) String() string {
	switch s {
	case LinkUp:
		return "up"
	case LinkLost:
		return "lost"
	case LinkClosed:
		return "closed"
	default:
		return "unknown"
	}
}

// RC は, 操縦量. どの値も -1 から 1 までで, 0 は操作なし. ドライバが機体の単位へ換算する.
type RC struct {
	// Right は, 左右の移動. 右が正.
	Right float64
	// Forward は, 前後の移動. 前が正.
	Forward float64
	// Up は, 上下の移動. 上が正.
	Up float64
	// Yaw は, 向きの回転. 上から見て時計回りが正.
	Yaw float64
}

// Clamp は, 各値を -1 から 1 までに収めた RC を返す. NaN は 0 にする.
func (rc RC) Clamp() RC {
	return RC{
		Right:   clamp(rc.Right),
		Forward: clamp(rc.Forward),
		Up:      clamp(rc.Up),
		Yaw:     clamp(rc.Yaw),
	}
}

func clamp(v float64) float64 {
	switch {
	case v != v:
		return 0
	case v > 1:
		return 1
	case v < -1:
		return -1
	default:
		return v
	}
}
