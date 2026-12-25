package fleet

import (
	"context"
	"errors"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/control"
	"github.com/yamaoki-lab/MORI/dwr/driver"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
)

// ErrNotConnected は, コマンドの応答と状態の受信が揃っていない時のエラー.
var ErrNotConnected = errors.New("fleet: 機体とつながっていません")

// Takeoff は, 操縦権の保持者からの離陸を受け付け, 応答待ちはバックグラウンドで行う.
// 離陸の成功応答だけで飛行の状態を判断しない.
func (f *Fleet) Takeoff(ctx context.Context, id, leaseID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.lookup(id)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	e.expire(time.Now())
	if !e.validLease(leaseID) {
		return ErrLease
	}
	if e.state.ConnectionState != connected || !e.sdkReady || !e.linkUp {
		return ErrNotConnected
	}
	if e.state.FlightState != grounded {
		return ErrFlight
	}
	// 単発操作の応答待ちは RPC の終了後も続ける. 実機の 7 〜 9 s の離陸応答より長い期限を設ける.
	command, cancel := context.WithTimeout(e.ctx, 16384*time.Millisecond)
	result, err := e.control.BeginTakeoff(command)
	if err != nil {
		cancel()
		return err
	}
	e.flightEpoch++
	epoch := e.flightEpoch
	e.takeoffFinished, e.airborneObserved = false, false
	e.flightStarted = monotime.Now()
	e.possibleFlight = true
	e.state.FlightState = takingOff
	e.operations.Go(func() {
		defer cancel()
		err := <-result
		at := monotime.Now()
		f.mu.Lock()
		defer f.mu.Unlock()
		if e.closing || e.flightEpoch != epoch {
			return
		}
		e.takeoffFinished = true
		if err == nil {
			e.maybeFlying()
			return
		}
		e.recordCommandFailure(pb.Command_COMMAND_TAKEOFF, err, at)
		switch {
		case errors.Is(err, driver.ErrNotSent):
			e.normal, e.override = rcSlot{}, rcSlot{}
			e.state.OverrideActive = false
			e.setGrounded()
		case e.airborneObserved:
			e.maybeFlying()
		default:
			if e.beginLand() != nil {
				f.changed(e)
			}
		}
	})
	f.changed(e)
	return nil
}

// Land は, 操縦権にかかわらず着陸を開始する. 再送は地上を確認するまで続ける.
// 着陸中の要求は同じ着陸にまとめる. 緊急停止の再送中は control.ErrBusy を返す.
func (f *Fleet) Land(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.lookup(id)
	if err != nil {
		return err
	}
	return e.beginLand()
}

// beginLand は, fleet.mu を保持して呼ぶ. ドライバの応答は待たない.
func (e *aircraft) beginLand() error {
	if e.linkClosed {
		return ErrNotConnected
	}
	if e.state.FlightState == landing {
		return nil
	}
	epoch := e.flightEpoch + 1
	result, err := e.control.BeginLandReporting(e.ctx, e.reportCommandFailures(pb.Command_COMMAND_LAND, epoch))
	if err != nil {
		return err
	}
	e.flightEpoch = epoch
	e.state.FlightState = landing
	e.revoke(time.Now(), ErrLease)
	e.fleet.changed(e)
	e.operations.Go(func() {
		err := <-result
		f := e.fleet
		f.mu.Lock()
		defer f.mu.Unlock()
		if err == nil && !e.closing && e.flightEpoch == epoch {
			e.setGrounded()
		}
	})
	return nil
}

// Emergency は, 操縦権や接続状態にかかわらず緊急停止を送る. 最初の送信の結果を返す.
func (f *Fleet) Emergency(id string) error {
	f.mu.Lock()
	e, err := f.lookup(id)
	if err != nil {
		f.mu.Unlock()
		return err
	}
	if e.linkClosed {
		f.mu.Unlock()
		return ErrNotConnected
	}
	epoch := e.flightEpoch + 1
	result, err := e.control.BeginEmergencyReporting(e.reportCommandFailures(pb.Command_COMMAND_EMERGENCY, epoch))
	if err != nil {
		f.mu.Unlock()
		return err
	}
	e.flightEpoch = epoch
	e.state.FlightState = stopped
	e.flightStarted = monotime.Now()
	e.stoppedCheck = control.NewLandedCheck()
	e.revoke(time.Now(), ErrLease)
	f.changed(e)
	f.mu.Unlock()
	return <-result
}

// reportCommandFailures は, その操作が現在の操作である間にコマンドの試行が失敗した時に監視側へ知らせる.
func (e *aircraft) reportCommandFailures(command pb.Command, epoch uint64) func(error) {
	return func(err error) {
		at := monotime.Now()
		f := e.fleet
		f.mu.Lock()
		defer f.mu.Unlock()
		if !e.closing && e.flightEpoch == epoch {
			e.recordCommandFailure(command, err, at)
			f.changed(e)
		}
	}
}

func (e *aircraft) recordCommandFailure(command pb.Command, err error, at monotime.Time) {
	if last := e.state.LastCommandFailure; last == nil || int64(at) >= last.MonoNs {
		e.state.LastCommandFailure = &pb.CommandFailure{Command: command, Message: err.Error(), MonoNs: int64(at)}
	}
}

// linkFailed は, 通信が途絶えた時の安全処理. 受信 goroutine から呼んでも応答待ちや Stop を行わない.
func (e *aircraft) linkFailed() {
	e.control.ResetLandingEvidence()
	if e.state.FlightState == stopped {
		e.stoppedCheck = control.NewLandedCheck()
		e.flightStarted = monotime.Now()
	}
	if e.state.FlightState == takingOff || e.state.FlightState == flying {
		e.beginLand()
	}
}

func (e *aircraft) setGrounded() {
	e.state.FlightState = grounded
	e.possibleFlight = false
	e.stoppedCheck = nil
	e.fleet.changed(e)
	e.notify()
}

func (e *aircraft) observeTelemetry(t *pb.Telemetry) {
	f := e.fleet
	f.mu.Lock()
	defer f.mu.Unlock()
	if e.closing || e.restarting || e.linkClosed {
		return
	}
	e.control.ObserveTelemetry(t)
	if monotime.Time(t.ReceiveMonoNs) < e.flightStarted {
		return
	}
	switch e.state.FlightState {
	case takingOff:
		// 高度の目標値は機体によって異なる. 地面から離れたことをテレメトリで確認する.
		e.airborneObserved = t.GetGroundDistanceM() > 0.1 || t.GetHeightM() > 0.1
		e.maybeFlying()
	case stopped:
		if e.stoppedCheck != nil && e.stoppedCheck(t) {
			e.setGrounded()
		}
	}
}

// maybeFlying は, 離陸の応答待ちが終わり, かつ状態で離床を確認した時に飛行中へ進める.
func (e *aircraft) maybeFlying() {
	if e.state.FlightState == takingOff && e.takeoffFinished && e.airborneObserved {
		e.state.FlightState = flying
		e.fleet.changed(e)
	}
}
