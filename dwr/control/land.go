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
	check   func(*dronev1alpha1.Telemetry) bool
}

// Land は, すぐに着陸を送る. テレメトリで着陸を確認するまで, または ctx の終了, 緊急停止, Stop まで送り直す.
// その間は新たな RC を受け流し, 飛行中であれば 0 の RC を送る.
// 着陸中または緊急停止の再送中は ErrBusy を返す. 複数の着陸要求をまとめる処理は fleet が行う.
// ドライバが未接続などのエラーを返しても再送する. 着陸を確認できず, ctx にも期限がなければ,
// 取り消し, 緊急停止, または Stop を受けるまで戻らない.
// 着陸を確認できずに終了した場合は, 終了の原因に最後のドライバのエラーも含める. 単なる応答待ちの期限切れは含めない.
func (c *Controller) Land(ctx context.Context) error {
	result, err := c.BeginLand(ctx)
	if err != nil {
		return err
	}
	return <-result
}

// BeginLand は, 着陸を開始して操作を止め, 再送は別の goroutine で行う.
func (c *Controller) BeginLand(ctx context.Context) (<-chan error, error) {
	return c.BeginLandReporting(ctx, nil)
}

// BeginLandReporting は, BeginLand と同じ操作を行い, 失敗した試行ごとに report を呼ぶ.
// 着陸全体を取り消した時と, 再送間隔内に応答が無かっただけの時は呼ばない. 機体は着陸し終えてから応答するためである.
func (c *Controller) BeginLandReporting(ctx context.Context, report func(error)) (<-chan error, error) {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return nil, ErrStopped
	}
	if c.landing != nil || c.emergencies != 0 {
		c.mu.Unlock()
		return nil, ErrBusy
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	check := c.isLanded
	if check == nil {
		check = NewLandedCheck()
	}
	l := &landing{cancel: cancel, started: monotime.Now(), check: check}
	c.lastLandAck = 0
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
	result := make(chan error, 1)
	go func() {
		defer c.wg.Done()
		defer cancel(nil)
		err := c.retryLand(ctx, report)
		c.mu.Lock()
		c.landing = nil
		if errors.Is(err, errLanded) {
			err = nil
		}
		c.mu.Unlock()
		result <- err
	}()
	return result, nil
}

func (c *Controller) retryLand(ctx context.Context, report func(error)) error {
	var lastErr error
	for ctx.Err() == nil {
		// 1 回の応答待ちは再送間隔を期限にし, 着陸全体を取り消す ctx とは分ける.
		next := time.Now().Add(c.landInterval)
		attempt, cancel := context.WithDeadline(ctx, next)
		err := c.driver.Land(attempt)
		cancel()
		if err == nil {
			c.mu.Lock()
			c.lastLandAck = monotime.Now()
			c.mu.Unlock()
		} else if ctx.Err() == nil && (errors.Is(err, driver.ErrNotSent) || !errors.Is(err, context.DeadlineExceeded)) {
			lastErr = err
			if report != nil {
				report(err)
			}
		}
		// すぐにエラーが返っても, 次の送信は前の送信から所定の間隔を空ける.
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	cause := context.Cause(ctx)
	if lastErr != nil {
		return errors.Join(cause, lastErr)
	}
	return cause
}

// ObserveTelemetry は, 着陸を命じた後に受け取った変換済みの状態 t を着陸の判断に使う.
// 応答待ちをやめた後も, 先に送った着陸が実行されたことを確認できる. isLanded は並行して呼ばれてもよく, 待たずに戻る必要がある.
func (c *Controller) ObserveTelemetry(t *dronev1alpha1.Telemetry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.lastLanding
	if t == nil || l == nil || monotime.Time(t.ReceiveMonoNs) < l.started || !l.check(t) {
		return
	}
	c.lastLanding = nil
	if c.active {
		c.groundNeutral = true
	}
	c.active = false
	c.notifyRC()
	l.cancel(errLanded)
}

// ResetLandingEvidence は, つながりが途絶えた時に着陸の判定を初めからやり直す.
// 着陸の再送は続ける. 独自の判定関数を使う場合は, 呼び出し側がその状態を初期化する.
func (c *Controller) ResetLandingEvidence() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if l := c.lastLanding; l != nil {
		l.started = monotime.Now()
		if c.isLanded == nil {
			l.check = NewLandedCheck()
		}
	}
}

// LastLandAck は, 最後に着陸の成功応答を受け取った単調時計の値. 着陸の判定には使わない.
func (c *Controller) LastLandAck() monotime.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastLandAck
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
// この判定は最後に見たモータの時間を記憶するため, 着陸ごとに新しく作る必要がある.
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
