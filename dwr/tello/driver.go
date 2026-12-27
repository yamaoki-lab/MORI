// Package tello は, Tello EDU のドローンドライバを提供する. 機体とは, SDK 2.0 の文字列コマンドを UDP でやり取りする.
package tello

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"sync"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
)

// DefaultAddr は, 機体が Wi-Fi のアクセスポイントになる時の, コマンドの宛先. SDK の説明書で定められた値.
const DefaultAddr = "192.168.10.1:8889"

// DefaultStateAddr は, 状態を受け取るローカルのアドレス. ポートは, SDK の説明書で定められた値.
const DefaultStateAddr = ":8890"

// DefaultVideoAddr は, 映像を受け取るローカルのアドレス. ポートは, SDK の説明書で定められた値.
const DefaultVideoAddr = ":11111"

// DefaultVideoPacketSize は, 2026-12-22 に Tello EDU 実機が送った映像パケットの大きさ.
// フレーム途中のパケットはすべて, ちょうどこの大きさだった.
const DefaultVideoPacketSize = 1460

// cameraID は, 前方のカメラの ID. SDK で映像を受け取れるカメラは, これだけ.
const cameraID = "front"

// connectInterval は, 応答が無い時に "command" と "streamon" を送り直す間隔.
const connectInterval = time.Second

// linkTimeout は, 状態が届かなくなってから, つながりが途絶えたとみなすまでの時間. 状態は約 100 ms ごとに届く.
const linkTimeout = 1024 * time.Millisecond

// linkCloseTimeout は, LinkLost になってから制御の終了を知らせるまでの猶予.
// Tello は命令が約 15 秒届かないと自動着陸する.
const linkCloseTimeout = 16384 * time.Millisecond

var (
	// ErrNotStarted は, 機体とつながっていない状態で命令した時のエラー.
	ErrNotStarted = errors.New("tello: 機体とつながっていません")
	// ErrNoRoute は, 機体への経路がないことを OS が報告した時のエラー.
	// 既定の経路があると, 機体の Wi-Fi に未接続でも返らないことがある.
	ErrNoRoute        = errors.New("tello: 機体へのネットワーク経路がありません")
	errAlreadyStarted = errors.New("tello: 既に Start が呼ばれています")
	// ErrBusy は, 前の命令の応答を待っている間に命令した時のエラー.
	ErrBusy = errors.New("tello: 前の命令の応答を待っています")
	// ErrSuperseded は, 応答を待っている間に, 着陸または緊急停止が割り込んだ時のエラー. 機体が命令を実行したかどうかは分からない.
	ErrSuperseded = errors.New("tello: 着陸または緊急停止が割り込みました")
)

// ReplyError は, 機体が命令に対して "ok" 以外を返した時のエラー.
type ReplyError struct {
	Command string
	Reply   string
}

func (e *ReplyError) Error() string {
	return fmt.Sprintf("tello: %s に %q が返りました", e.Command, e.Reply)
}

// Config は, Driver の設定.
type Config struct {
	// Addr は, コマンドの宛先. 空なら DefaultAddr.
	Addr string
	// LocalAddr は, コマンドを送るローカルのアドレス (例: ":8889"). 空なら, 空いているポートを使う.
	LocalAddr string
	// StateAddr は, 状態を受け取るローカルのアドレス. 空なら DefaultStateAddr. 実機は送り先のポートを変えられないので, 変えるのはテストの時だけ.
	StateAddr string
	// VideoAddr は, 映像を受け取るローカルのアドレス. 空なら DefaultVideoAddr. StateAddr と同じく, 変えるのはテストの時だけ.
	VideoAddr string
	// VideoPacketSize は, 機体が映像を分割して送る時の, パケットの大きさ (バイト). 意味は h264.NewSplitter の packetSize と同じ.
	// 0 なら DefaultVideoPacketSize.
	// 負の値は大きさが不明であることを意味し, 各フレームは次のフレームの先頭の NAL ユニットが届いてから渡される.
	// 実際より大きい値にすると, 全てのフレームが途中で切れる.
	VideoPacketSize int
}

// Driver は, Tello EDU 1 機と通信する driver.Driver.
//
// 機体の応答にはどの命令への応答かが書かれていないので, 応答を待つ命令は同時に 1 つだけにする.
// 後から来た離陸は, 待たせずに ErrBusy で断る. 待たせると, 着陸の後に離陸が実行されうる.
// 着陸は, 前の命令を待たずに割り込む.
type Driver struct {
	cfg              Config
	connectInterval  time.Duration
	linkTimeout      time.Duration
	linkCloseTimeout time.Duration

	mu   sync.Mutex
	link *link // つながっていない時は nil.
}

var _ driver.Driver = (*Driver)(nil)

// New は, 設定 cfg の Driver を返す. Start を呼ぶまで通信しない.
func New(cfg Config) *Driver {
	if cfg.Addr == "" {
		cfg.Addr = DefaultAddr
	}
	if cfg.StateAddr == "" {
		cfg.StateAddr = DefaultStateAddr
	}
	if cfg.VideoAddr == "" {
		cfg.VideoAddr = DefaultVideoAddr
	}
	switch {
	case cfg.VideoPacketSize == 0:
		cfg.VideoPacketSize = DefaultVideoPacketSize
	case cfg.VideoPacketSize < 0:
		cfg.VideoPacketSize = 0 // h264.NewSplitter は 0 を不明として扱う.
	}
	return &Driver{cfg: cfg, connectInterval: connectInterval, linkTimeout: linkTimeout, linkCloseTimeout: linkCloseTimeout}
}

// Cameras は, driver.Driver を実装する.
func (d *Driver) Cameras() []driver.Camera {
	return []driver.Camera{{ID: cameraID, Codec: dronev1alpha1.VideoCodec_VIDEO_CODEC_H264}}
}

// Start は, driver.Driver を実装する. 機体が応答するか, ctx が終わるまで試し続ける.
// 経路が無ければすぐ ErrNoRoute を返す. Wi-Fi の再接続中に失敗した場合, 呼び出し側で再試行する.
// 既定の経路が使われることがあるため, ErrNoRoute が返らなくても機体の Wi-Fi への接続は確認できない.
// command に応答があれば成功とし, streamon はバックグラウンドで送り直す. 状態と映像が届くのは待たない. 機体が応答する前や, Start が失敗して戻るまでの間にも, 届いたものを sink へ渡すことがある.
func (d *Driver) Start(ctx context.Context, sink driver.Sink) error {
	l, err := d.open(sink)
	if err != nil {
		if sink != nil && !errors.Is(err, errAlreadyStarted) {
			sink.Link(driver.LinkLost)
		}
		return err
	}
	if err := l.retry(ctx, "command", d.connectInterval); err != nil {
		d.close(l)
		return fmt.Errorf("tello: 機体とつながりませんでした: %w", err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	select {
	case <-l.closed:
		return ErrNotStarted
	default:
		close(l.ready)
		return nil
	}
}

func (d *Driver) open(sink driver.Sink) (*link, error) {
	remote, err := net.ResolveUDPAddr("udp4", d.cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("tello: 機体のアドレスが正しくありません: %w", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.link != nil {
		return nil, errAlreadyStarted
	}
	conn, err := listen("コマンド", d.cfg.LocalAddr)
	if err != nil {
		return nil, err
	}
	state, err := listen("状態", d.cfg.StateAddr)
	if err != nil {
		conn.Close()
		return nil, err
	}
	video, err := listen("映像", d.cfg.VideoAddr)
	if err != nil {
		conn.Close()
		state.Close()
		return nil, err
	}
	d.link = newLink(conn, remote.AddrPort())
	d.link.receiveState(state, sink, d.linkTimeout, d.linkCloseTimeout)
	d.link.receiveVideo(video, sink, d.cfg.VideoPacketSize)
	go d.link.startVideo(sink, d.connectInterval)
	return d.link, nil
}

// listen は, 用途 use のためのローカルのアドレス addr で待ち受ける. addr が空なら, 空いているポートを使う.
func listen(use, addr string) (*net.UDPConn, error) {
	if addr == "" {
		addr = ":0"
	}
	local, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return nil, fmt.Errorf("tello: %s用のローカルのアドレスが正しくありません: %w", use, err)
	}
	conn, err := net.ListenUDP("udp4", local)
	if err != nil {
		return nil, fmt.Errorf("tello: %s用のポートを開けませんでした: %w", use, err)
	}
	return conn, nil
}

// close は, l を閉じる. Stop と並行して呼ばれても, 後から Start された別の link は閉じない.
func (d *Driver) close(l *link) error {
	err := l.close()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.link == l {
		d.link = nil
	}
	return err
}

// Stop は, driver.Driver を実装する. 機体は着陸させない.
func (d *Driver) Stop() error {
	l := d.current()
	if l == nil {
		return nil
	}
	return d.close(l)
}

func (d *Driver) current() *link {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.link
}

// Takeoff は, driver.Driver を実装する. 機体は, 離陸し終えてから応答する.
func (d *Driver) Takeoff(ctx context.Context) error {
	return d.request(ctx, "takeoff", false)
}

// Land は, driver.Driver を実装する. 機体は, 着陸し終えてから応答する.
// 応答を待っている命令があれば, 割り込んですぐに送る. 届いたかどうかを確かめて送り直すことはしない. 繰り返し呼ぶと, そのたびに送る.
// ctx が送信前に終わっていれば送らない. 終了処理では, 取り消された ctx とは別に送信の期限を設ける.
// 割り込んだ命令の応答が遅れて届くと, 着陸の応答と区別できない.
func (d *Driver) Land(ctx context.Context) error {
	return d.request(ctx, "land", true)
}

func (d *Driver) request(ctx context.Context, cmd string, urgent bool) error {
	l := d.current()
	if l == nil || !l.started() {
		return fmt.Errorf("%w: %w", driver.ErrNotSent, ErrNotStarted)
	}
	return l.request(ctx, cmd, urgent)
}

// Emergency は, driver.Driver を実装する. 応答を待っている命令があれば, 割り込んですぐに送る. 繰り返し呼ぶと, そのたびに送る.
// 緊急停止への ok は, 次の応答待ち命令の応答として受け取られることがある.
func (d *Driver) Emergency() error {
	l := d.current()
	if l == nil {
		return ErrNotStarted
	}
	return l.emergency()
}

// SendRC は, driver.Driver を実装する.
func (d *Driver) SendRC(rc driver.RC) error {
	l := d.current()
	if l == nil || !l.started() {
		return ErrNotStarted
	}
	return l.send(rcCommand(rc))
}

// rcCommand は, 操縦量を機体の単位 (-100 から 100 までの整数) に換算した rc コマンドにする.
func rcCommand(rc driver.RC) string {
	rc = rc.Clamp()
	unit := func(v float64) int { return int(math.Round(v * 100)) }
	// SDK の a, b, c, d はそれぞれ右, 前, 上, 右旋回が正.
	return fmt.Sprintf("rc %d %d %d %d", unit(-rc.X), unit(rc.Z), unit(rc.Y), unit(-rc.Yaw))
}
