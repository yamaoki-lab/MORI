package fleet

import (
	"context"
	"errors"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/control"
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
		<-result
		f.mu.Lock()
		defer f.mu.Unlock()
		if !e.closing && e.flightEpoch == epoch {
			e.takeoffFinished = true
			e.maybeFlying()
		}
	})
	f.changed(e)
	return nil
}

// Land は, 操縦権にかかわらず着陸を開始する. 再送は地上を確認するまで続ける.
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
	if e.state.FlightState == landing {
		return nil
	}
	result, err := e.control.BeginLand(e.ctx)
	if err != nil {
		return err
	}
	e.flightEpoch++
	epoch := e.flightEpoch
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
	result, err := e.control.BeginEmergency()
	if err != nil {
		f.mu.Unlock()
		return err
	}
	e.flightEpoch++
	e.state.FlightState = stopped
	e.flightStarted = monotime.Now()
	e.stoppedCheck = control.NewLandedCheck()
	e.revoke(time.Now(), ErrLease)
	f.changed(e)
	f.mu.Unlock()
	return <-result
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
	if e.closing || e.restarting {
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
