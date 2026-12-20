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
)

// DefaultAddr は, 機体が Wi-Fi のアクセスポイントになる時の, コマンドの宛先. SDK の説明書で定められた値.
const DefaultAddr = "192.168.10.1:8889"

// connectInterval は, 応答が無い時に "command" を送り直す間隔.
const connectInterval = time.Second

// ErrNotStarted は, 機体とつながっていない状態で命令した時のエラー.
var ErrNotStarted = errors.New("tello: 機体とつながっていません")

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
}

// Driver は, Tello EDU 1 機と通信する. 離着陸, 緊急停止, 映像, およびテレメトリには, まだ対応していない.
type Driver struct {
	cfg             Config
	connectInterval time.Duration

	mu   sync.Mutex
	link *link // つながっていない時は nil.
}

// New は, 設定 cfg の Driver を返す. Start を呼ぶまで通信しない.
func New(cfg Config) *Driver {
	if cfg.Addr == "" {
		cfg.Addr = DefaultAddr
	}
	return &Driver{cfg: cfg, connectInterval: connectInterval}
}

// Cameras は, driver.Driver を実装する. 映像にはまだ対応していないので, 何も返さない.
func (d *Driver) Cameras() []driver.Camera {
	return nil
}

// Start は, driver.Driver を実装する. 機体が応答するか, ctx が終わるまで試し続ける.
func (d *Driver) Start(ctx context.Context, _ driver.Sink) error {
	l, err := d.open()
	if err != nil {
		return err
	}
	if err := l.connect(ctx, d.connectInterval); err != nil {
		d.close(l)
		return fmt.Errorf("tello: 機体とつながりませんでした: %w", err)
	}
	return nil
}

func (d *Driver) open() (*link, error) {
	remote, err := net.ResolveUDPAddr("udp4", d.cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("tello: 機体のアドレスが正しくありません: %w", err)
	}
	local := &net.UDPAddr{}
	if d.cfg.LocalAddr != "" {
		if local, err = net.ResolveUDPAddr("udp4", d.cfg.LocalAddr); err != nil {
			return nil, fmt.Errorf("tello: ローカルのアドレスが正しくありません: %w", err)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.link != nil {
		return nil, errors.New("tello: 既に Start が呼ばれています")
	}
	conn, err := net.ListenUDP("udp4", local)
	if err != nil {
		return nil, fmt.Errorf("tello: コマンド用のポートを開けませんでした: %w", err)
	}
	d.link = newLink(conn, remote.AddrPort())
	return d.link, nil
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

// SendRC は, driver.Driver を実装する.
func (d *Driver) SendRC(rc driver.RC) error {
	l := d.current()
	if l == nil {
		return ErrNotStarted
	}
	return l.send(rcCommand(rc))
}

// rcCommand は, 操縦量を機体の単位 (-100 から 100 までの整数) に換算した rc コマンドにする.
func rcCommand(rc driver.RC) string {
	rc = rc.Clamp()
	unit := func(v float64) int { return int(math.Round(v * 100)) }
	return fmt.Sprintf("rc %d %d %d %d", unit(rc.Right), unit(rc.Forward), unit(rc.Up), unit(rc.Yaw))
}
