// Package control は, 1 機への命令と安全のための再送を管理する.
package control

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
)

const (
	rcTTL             = 512 * time.Millisecond
	rcInterval        = 1024 * time.Millisecond
	emergencyInterval = 256 * time.Millisecond
	emergencyCount    = 4
)

var (
	// ErrStopped は, Stop の開始後に命令した時のエラー.
	ErrStopped = errors.New("control: 停止しています")
	// ErrBusy は, 飛行中か安全コマンドの処理中に新たな離陸を要求した時のエラー.
	ErrBusy = errors.New("control: 飛行中か安全コマンドの処理中です")
)

// Controller は, 接続した Driver 1 台への命令を受け付ける. 各メソッドは並行して呼べる.
// Driver の Start は呼び出し側が行い, 以後の命令と Stop は Controller を通す.
// Stop した Controller は再利用しない.
type Controller struct {
	driver driver.Driver

	// テスト時は newController で時間を短くする.
	rcTTL, rcInterval, emergencyInterval time.Duration

	mu            sync.Mutex
	stopped       bool
	active        bool // 離陸を試み, まだ地上にいると判断できない状態.
	takeoffCancel context.CancelFunc
	emergencies   int
	rc            driver.RC
	expires       time.Time
	resend        time.Time

	// RC の送出順だけを揃える. 応答待ちや緊急停止はこのロックを使わない.
	rcMu        sync.Mutex
	wake        chan struct{}
	done        chan struct{}
	wg          sync.WaitGroup
	emergencyWG sync.WaitGroup

	stopOnce sync.Once
	stopErr  error
}

// New は, 接続した d への送信ループを作る. 離陸を命じるまでは RC を送らない.
func New(d driver.Driver) *Controller {
	return newController(d, rcTTL, rcInterval, emergencyInterval)
}

func newController(d driver.Driver, ttl, resend, emergency time.Duration) *Controller {
	c := &Controller{
		driver: d, rcTTL: ttl, rcInterval: resend, emergencyInterval: emergency,
		wake: make(chan struct{}, 1), done: make(chan struct{}),
	}
	c.wg.Go(c.runRC)
	return c
}

// Takeoff は, 離陸を 1 回送ってドライバの結果を返す. 応答が失われても飛行中として RC を送り続ける.
func (c *Controller) Takeoff(ctx context.Context) error {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return ErrStopped
	}
	if c.active || c.takeoffCancel != nil || c.emergencies != 0 {
		c.mu.Unlock()
		return ErrBusy
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	c.takeoffCancel = cancel
	c.active = true
	c.rc = driver.RC{}
	c.expires = time.Now().Add(c.rcTTL)
	c.resend = time.Time{}
	c.notifyRC()
	c.wg.Add(1)
	c.mu.Unlock()
	defer c.wg.Done()
	defer cancel()

	err := c.driver.Takeoff(ctx)
	c.mu.Lock()
	c.takeoffCancel = nil
	c.mu.Unlock()
	return err
}

// SendRC は, 飛行中なら新しい操作をすぐ送る. 地上では操作を受け流す.
func (c *Controller) SendRC(rc driver.RC) error {
	c.rcMu.Lock()
	defer c.rcMu.Unlock()
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return ErrStopped
	}
	if !c.active {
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
	return c.driver.SendRC(rc)
}

// Emergency は, 応答待ちに割り込み, 緊急停止をすぐ送り, 最初の送信の結果を返す. 残りはバックグラウンドで送る.
func (c *Controller) Emergency() error {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return ErrStopped
	}
	c.active = false
	c.notifyRC()
	if c.takeoffCancel != nil {
		c.takeoffCancel()
	}
	c.emergencies++
	c.emergencyWG.Add(1)
	c.mu.Unlock()

	err := c.driver.Emergency()
	go c.repeatEmergency()
	return err
}

func (c *Controller) repeatEmergency() {
	defer c.emergencyWG.Done()
	defer func() {
		c.mu.Lock()
		c.emergencies--
		c.mu.Unlock()
	}()
	for i := 1; i < emergencyCount; i++ {
		time.Sleep(c.emergencyInterval)
		c.driver.Emergency()
	}
}

// Stop は, 新しい命令を断り, 緊急停止の再送が終わってからドライバを止め, 全ての送信処理の終了を待つ.
func (c *Controller) Stop() error {
	c.stopOnce.Do(func() {
		c.mu.Lock()
		c.stopped = true
		c.active = false
		close(c.done)
		if c.takeoffCancel != nil {
			c.takeoffCancel()
		}
		c.mu.Unlock()
		c.emergencyWG.Wait()
		c.stopErr = c.driver.Stop()
		c.wg.Wait()
	})
	return c.stopErr
}
