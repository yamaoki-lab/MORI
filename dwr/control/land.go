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

var errLanded = errors.New("control: 着陸を確認しました")

type landing struct {
	cancel  context.CancelCauseFunc
	started monotime.Time
}

// Land は, すぐに着陸を送る. 応答かテレメトリで着陸を確認するまで, または ctx の終了, 緊急停止, Stop まで送り直す.
// その間は新たな RC を受け流し, 飛行中であれば 0 の RC を送る.
func (c *Controller) Land(ctx context.Context) error {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return ErrStopped
	}
	if c.landing != nil || c.emergencies != 0 {
		c.mu.Unlock()
		return ErrBusy
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	l := &landing{cancel: cancel, started: monotime.Now()}
	c.landing = l
	c.lastLanding = l
	if c.takeoffCancel != nil {
		c.takeoffCancel()
	}
	if c.active {
		c.rc = driver.RC{}
		c.expires = time.Time{}
		c.resend = time.Now()
		c.notifyRC()
	}
	c.wg.Add(1)
	c.mu.Unlock()
	defer c.wg.Done()
	defer cancel(nil)

	err := c.retryLand(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.landing = nil
	if err == nil || errors.Is(err, errLanded) {
		c.lastLanding = nil
		c.active = false
		c.notifyRC()
		return nil
	}
	return err
}

func (c *Controller) retryLand(ctx context.Context) error {
	for ctx.Err() == nil {
		next := time.Now().Add(c.landInterval)
		attempt, cancel := context.WithDeadline(ctx, next)
		err := c.driver.Land(attempt)
		cancel()
		if err == nil {
			return nil
		}
		// すぐにエラーが返っても, 次の送信は前の送信から所定の間隔を空ける.
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return context.Cause(ctx)
}

// ObserveTelemetry は, 着陸を命じた後に受け取った変換済みの状態 t を着陸の判断に使う.
// 応答待ちをやめた後も, 先に送った着陸が実行されたことを確認できる. isLanded は並行して呼ばれてもよく, 待たずに戻る必要がある.
func (c *Controller) ObserveTelemetry(t *dronev1alpha1.Telemetry) {
	c.mu.Lock()
	l := c.lastLanding
	c.mu.Unlock()
	if t == nil || l == nil || monotime.Time(t.ReceiveMonoNs) < l.started || !c.isLanded(t) {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastLanding == l {
		c.lastLanding = nil
		c.active = false
		c.notifyRC()
		l.cancel(errLanded)
	}
}

// motorStopTime は, モータが停止したとみなすためにモータの時間が変わらないままでいる必要がある期間.
// モータの時間は秒単位の整数で数えられ, Tello EDU 実機では離陸後に 0 から初めて増えるまで約 1.3 s かかった.
const motorStopTime = 2 * time.Second

// NewLandedCheck は既定の着陸判定を返す: 地面までの距離が正かつ 10 cm 以下で,
// モータの時間が motorStopTime の間変わらないままでいること.
// どちらの値も機体から報告されている必要がある.
//
// 高さは使わない: Tello EDU 実機では着地後の 2 〜 3 s の間, -10 〜 50 cm の高さが報告された.
// 離陸コマンドを送った後の約 1 s も 10 cm を示すため, 地面までの距離だけでも十分ではない.
//
// この判定は最後に見たモータの時間を記憶するため, Controller ごとに専用のものが必要になる.
// 並行に呼び出してよい.
func NewLandedCheck() func(*dronev1alpha1.Telemetry) bool {
	var (
		mu        sync.Mutex
		seen      bool
		motorTime float64
		since     monotime.Time
	)
	return func(t *dronev1alpha1.Telemetry) bool {
		if t == nil || t.MotorTimeS == nil || t.GroundDistanceM == nil {
			return false
		}
		at := monotime.Time(t.ReceiveMonoNs)
		mu.Lock()
		if !seen || t.GetMotorTimeS() != motorTime {
			seen, motorTime, since = true, t.GetMotorTimeS(), at
		}
		stopped := time.Duration(at-since) >= motorStopTime
		mu.Unlock()
		return stopped && t.GetGroundDistanceM() > 0 && t.GetGroundDistanceM() <= 0.1
	}
}
