// Package control は, 1 機への命令と安全のための再送を管理する.
package control

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
)

const (
	rcTTL             = 512 * time.Millisecond
	rcInterval        = 1024 * time.Millisecond
	stopRCGrace       = 256 * time.Millisecond
	landInterval      = 1024 * time.Millisecond
	emergencyInterval = 256 * time.Millisecond
	emergencyCount    = 4
)

var (
	// ErrStopped は, Stop の開始後に命令した時のエラー.
	ErrStopped = errors.New("control: 停止しています")
	// ErrBusy は, 飛行中や安全コマンドの処理中で, 離陸または着陸を新たに始められない時のエラー.
	ErrBusy = errors.New("control: 飛行中か安全コマンドの処理中です")
	// ErrGrounded は, 地上と判断して RC を送らなかった時のエラー.
	ErrGrounded = errors.New("control: 地上では RC を送れません")
	// ErrEmergency は, 着陸の途中で緊急停止が割り込んだ時のエラー.
	ErrEmergency = errors.New("control: 緊急停止が割り込みました")
)

// Controller は, Driver 1 台への命令を受け付ける. 各メソッドは並行して呼べる.
// Driver の Start は呼び出し側が行い, 成功した後の命令と Stop は Controller を通す.
// Stop した Controller は再利用しない.
type Controller struct {
	driver driver.Driver

	// テスト時は newController で時間を短くする.
	rcTTL, rcInterval, landInterval, emergencyInterval time.Duration
	isLanded                                           func(*dronev1alpha1.Telemetry) bool

	mu            sync.Mutex
	stopped       bool
	active        bool // 離陸を試み, まだ地上にいると判断できない状態.
	takeoffCancel context.CancelFunc
	landing       *landing
	lastLandAck   monotime.Time
	lastLanding   *landing // 応答待ちをやめても, 機体に届いた着陸の結果は状態から判断できる.
	emergencies   int
	rc            driver.RC
	groundNeutral bool // 着陸を確認した後, 最後に送った RC を 0 に戻す必要があるかを表す.
	expires       time.Time
	resend        time.Time

	// RC の送出順だけを揃える. 応答待ちや緊急停止はこのロックを使わない.
	rcMu        sync.Mutex
	lastRC      driver.RC // 最後に送信できた操作. rcMu で守る.
	wake        chan struct{}
	done        chan struct{}
	wg          sync.WaitGroup
	emergencyWG sync.WaitGroup

	stopOnce sync.Once
	stopErr  error
}

// New は, d への送信ループを作る. Driver の Start より前に作ってもよく, 離陸を命じるまでは RC を送らない.
// isLanded は, 着陸したかを変換済みのテレメトリから判断する関数. nil なら着陸ごとに NewLandedCheck で新しい判定を作る.
// NewLandedCheck() の結果を直接渡すと, 同じ判定を複数の着陸で使い回すことになる.
// 呼び出し側は telemetry.Convert で変換した状態を ObserveTelemetry に渡す.
func New(d driver.Driver, isLanded func(*dronev1alpha1.Telemetry) bool) *Controller {
	return newController(d, isLanded, rcTTL, rcInterval, landInterval, emergencyInterval)
}

func newController(d driver.Driver, isLanded func(*dronev1alpha1.Telemetry) bool, ttl, resend, land, emergency time.Duration) *Controller {
	c := &Controller{
		driver: d, isLanded: isLanded, rcTTL: ttl, rcInterval: resend, landInterval: land, emergencyInterval: emergency,
		wake: make(chan struct{}, 1), done: make(chan struct{}),
	}
	c.wg.Go(c.runRC)
	return c
}

// Takeoff は, 離陸を 1 回送ってドライバの結果を返す. 応答が失われても飛行中として RC を送り続ける.
func (c *Controller) Takeoff(ctx context.Context) error {
	result, err := c.BeginTakeoff(ctx)
	if err != nil {
		return err
	}
	return <-result
}

// BeginTakeoff は, 離陸の開始を確定し, 応答待ちを別の goroutine で行う. 結果を受け取るまで待つ必要はない.
func (c *Controller) BeginTakeoff(ctx context.Context) (<-chan error, error) {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return nil, ErrStopped
	}
	if c.active || c.takeoffCancel != nil || c.landing != nil || c.emergencies != 0 {
		c.mu.Unlock()
		return nil, ErrBusy
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	c.takeoffCancel = cancel
	c.lastLanding = nil
	c.lastLandAck = 0
	c.active = true
	c.rc = driver.RC{}
	c.expires = time.Now().Add(c.rcTTL)
	c.resend = time.Time{}
	c.notifyRC()
	c.wg.Add(1)
	c.mu.Unlock()
	result := make(chan error, 1)
	go func() {
		defer c.wg.Done()
		defer cancel()
		err := c.driver.Takeoff(ctx)
		c.mu.Lock()
		c.takeoffCancel = nil
		if errors.Is(err, driver.ErrNotSent) {
			c.active = false
			c.notifyRC()
		}
		c.mu.Unlock()
		result <- err
	}()
	return result, nil
}

// SendRC は, 飛行中なら新しい操作をすぐ送る. 地上では ErrGrounded を返し, 着陸処理中の操作は無視する.
func (c *Controller) SendRC(rc driver.RC) error {
	c.rcMu.Lock()
	defer c.rcMu.Unlock()
	c.mu.Lock()
	if c.active && c.landing == nil && c.groundNeutral {
		// 着陸の直後に再離陸しても, 新しい操作より先に前の飛行の RC を 0 に戻す.
		c.wg.Add(1)
		defer c.wg.Done()
		c.groundNeutral = false
		c.mu.Unlock()
		c.sendGroundNeutral()
		c.mu.Lock()
	}
	if c.stopped {
		c.mu.Unlock()
		return ErrStopped
	}
	if !c.active {
		c.mu.Unlock()
		return ErrGrounded
	}
	if c.landing != nil {
		c.mu.Unlock()
		return nil
	}
	c.rc = rc
	now := time.Now()
	c.expires = now.Add(c.rcTTL)
	c.resend = now.Add(c.rcInterval)
	c.notifyRC()
	c.wg.Add(1)
	c.mu.Unlock()
	defer c.wg.Done()
	return c.writeRC(rc)
}

// SetRC は, 送信を待たず, 次に送る操作と期限を置き換える. validFor が 0 以下なら直ちに 0 を送る.
// 地上や着陸中は操作を無視する. SendRC と同じ送信ループを使う.
func (c *Controller) SetRC(rc driver.RC, validFor time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped || !c.active || c.landing != nil {
		return
	}
	now := time.Now()
	c.rc, c.expires, c.resend = rc, now.Add(validFor), now
	c.notifyRC()
}

// Emergency は, 応答待ちに割り込み, 緊急停止をすぐ送り, 最初の送信の結果を返す. 残りはバックグラウンドで送る.
func (c *Controller) Emergency() error {
	result, err := c.BeginEmergency()
	if err != nil {
		return err
	}
	return <-result
}

// BeginEmergency は, 即座に RC と他の応答待ちを打ち切り, 緊急停止の送信を開始する.
func (c *Controller) BeginEmergency() (<-chan error, error) {
	return c.BeginEmergencyReporting(nil)
}

// BeginEmergencyReporting は, BeginEmergency と同じ操作を行い, 送信が失敗するたびに report を呼ぶ.
func (c *Controller) BeginEmergencyReporting(report func(error)) (<-chan error, error) {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return nil, ErrStopped
	}
	c.active = false
	c.groundNeutral = false
	c.lastLanding = nil
	c.notifyRC()
	if c.takeoffCancel != nil {
		c.takeoffCancel()
	}
	if c.landing != nil {
		c.landing.cancel(ErrEmergency)
	}
	c.emergencies++
	c.emergencyWG.Add(1)
	c.mu.Unlock()

	result := make(chan error, 1)
	go func() {
		defer c.emergencyWG.Done()
		defer func() {
			c.mu.Lock()
			c.emergencies--
			c.mu.Unlock()
		}()
		send := func() error {
			err := c.driver.Emergency()
			if err != nil && report != nil {
				report(err)
			}
			return err
		}
		result <- send()
		for i := 1; i < emergencyCount; i++ {
			time.Sleep(c.emergencyInterval)
			send()
		}
	}()
	return result, nil
}

// LinkClosed は, 機体に操作が届かなくなった時に RC と応答待ちを打ち切る.
// ドライバの終了は別の goroutine で Stop を呼んで行う.
func (c *Controller) LinkClosed() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancelFlight()
	c.notifyRC()
}

func (c *Controller) cancelFlight() {
	c.active = false
	c.groundNeutral = false
	c.lastLanding = nil
	if c.takeoffCancel != nil {
		c.takeoffCancel()
	}
	if c.landing != nil {
		c.landing.cancel(ErrStopped)
	}
}

// Stop は, 新しい命令を断り, 緊急停止の再送が終わってからドライバを止め, 全ての送信処理の終了を待つ.
// 飛行中, または着陸時に最後の RC を 0 に戻す処理が残っていれば, 0 の送信を試みる. 送信が滞れば, 猶予の後にドライバを止めて送信を打ち切る.
func (c *Controller) Stop() error {
	c.stopOnce.Do(func() {
		c.mu.Lock()
		c.stopped = true
		active, groundNeutral := c.active, c.groundNeutral
		c.cancelFlight()
		close(c.done)
		c.mu.Unlock()
		c.emergencyWG.Wait()
		if active || groundNeutral {
			c.stopErr = c.stopWithNeutralRC(active)
		} else {
			c.stopErr = c.driver.Stop()
		}
		c.wg.Wait()
	})
	return c.stopErr
}
