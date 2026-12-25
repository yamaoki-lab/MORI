package control

import (
	"context"
	"errors"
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

// DefaultLanded は, 離陸地点と同じ高さにいて, 地面までの距離が正かつ 10 cm 以下の時に着陸したと判断する.
// 実機での確認前の仮の判断であり, どちらの値も機体が報告している必要がある.
func DefaultLanded(t *dronev1alpha1.Telemetry) bool {
	return t != nil && t.HeightM != nil && t.GroundDistanceM != nil &&
		t.GetHeightM() == 0 && t.GetGroundDistanceM() > 0 && t.GetGroundDistanceM() <= 0.1
}
