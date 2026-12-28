package fleet

import (
	"context"
	"errors"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
)

const (
	askTimeout      = 8192 * time.Millisecond
	leaseTimeout    = 4096 * time.Millisecond
	rcTimeout       = 512 * time.Millisecond
	overrideTimeout = 512 * time.Millisecond
	allow           = pb.LeasePolicy_LEASE_POLICY_ALLOW
	ask             = pb.LeasePolicy_LEASE_POLICY_ASK
	lock            = pb.LeasePolicy_LEASE_POLICY_LOCK
)

var (
	ErrLease        = errors.New("fleet: 操縦権を保持していません")
	ErrLeaseLocked  = errors.New("fleet: 操縦権がロックされています")
	ErrLeaseDenied  = errors.New("fleet: 操縦権の引き継ぎが拒否されました")
	ErrLeaseTimeout = errors.New("fleet: 操縦権の要求が時間切れになりました")
	ErrLeasePolicy  = errors.New("fleet: 操縦権のポリシーが正しくありません")
)

type leaseRequest struct {
	name          string
	policy        pb.LeasePolicy
	takeOnTimeout bool
	expires       time.Time
	result        chan leaseResult
}
type leaseResult struct {
	lease *pb.Lease
	err   error
}
type rcSlot struct {
	rc      driver.RC
	expires time.Time
}

func validPolicy(p pb.LeasePolicy) bool { return p == allow || p == ask || p == lock }

// AcquireLease は, 操縦権を取得する. ASK の場合だけ保持者の応答または期限を待つ.
func (f *Fleet) AcquireLease(ctx context.Context, id, name string, policy pb.LeasePolicy, takeOnTimeout bool) (*pb.Lease, error) {
	if !validPolicy(policy) {
		return nil, ErrLeasePolicy
	}
	f.mu.Lock()
	e, err := f.lookup(id)
	if err != nil {
		f.mu.Unlock()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		f.mu.Unlock()
		return nil, err
	}
	now := time.Now()
	e.expire(now)
	if e.state.FlightState == landing || e.state.FlightState == stopped {
		f.mu.Unlock()
		return nil, ErrFlight
	}
	if e.state.Lease == nil || e.state.Lease.Policy == allow {
		lease := e.grant(name, policy, now)
		f.changed(e)
		f.mu.Unlock()
		return lease, nil
	}
	if e.state.Lease.Policy == lock {
		f.mu.Unlock()
		return nil, ErrLeaseLocked
	}
	if e.pending != nil {
		f.mu.Unlock()
		return nil, ErrBusy
	}
	r := &leaseRequest{name: name, policy: policy, takeOnTimeout: takeOnTimeout, expires: now.Add(askTimeout), result: make(chan leaseResult, 1)}
	e.pending = r
	e.state.PendingLeaseRequest = &pb.LeaseRequest{RequestId: newUUID(), RequesterName: name, ExpireMonoNs: int64(monotime.Now() + monotime.Time(askTimeout))}
	e.signalLease()
	f.changed(e)
	f.mu.Unlock()
	select {
	case result := <-r.result:
		return result.lease, result.err
	case <-ctx.Done():
		f.mu.Lock()
		defer f.mu.Unlock()
		if e.pending == r {
			e.finishRequest(ctx.Err(), false, time.Now())
			f.changed(e)
		}
		result := <-r.result // 許可とキャンセルが並行した時は, 確定した結果を返す.
		return result.lease, result.err
	}
}

// grant は, 操縦権を入れ替える. fleet.mu を保持して呼ぶ.
func (e *aircraft) grant(name string, p pb.LeasePolicy, now time.Time) *pb.Lease {
	e.state.Lease = &pb.Lease{LeaseId: newUUID(), HolderName: name, Policy: p, AcquireMonoNs: int64(monotime.Now())}
	e.leaseExpires = now.Add(leaseTimeout)
	e.normal = rcSlot{}
	e.applyRC(now)
	e.signalLease()
	return proto.CloneOf(e.state.Lease)
}

func (e *aircraft) finishRequest(err error, grant bool, now time.Time) {
	r := e.pending
	if r == nil {
		return
	}
	e.pending = nil
	e.state.PendingLeaseRequest = nil
	var result leaseResult
	if grant {
		result.lease = e.grant(r.name, r.policy, now)
	} else {
		result.err = err
	}
	r.result <- result
	e.signalLease()
}

func (e *aircraft) validLease(leaseID string) bool {
	return leaseID != "" && e.state.Lease != nil && e.state.Lease.LeaseId == leaseID
}

// release は, 保持者を外す. 空いた操縦権への保留中の要求は引き継ぐ.
func (e *aircraft) release(now time.Time) {
	e.state.Lease = nil
	e.leaseExpires = time.Time{}
	e.normal = rcSlot{}
	if e.pending != nil {
		e.finishRequest(nil, true, now)
	} else {
		e.applyRC(now)
	}
	e.signalLease()
}

// ReleaseLease は, 保持する操縦権を解放し, 通常の RC を 0 に戻す.
func (f *Fleet) ReleaseLease(id, leaseID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.lookup(id)
	if err != nil {
		return err
	}
	now := time.Now()
	e.expire(now)
	if !e.validLease(leaseID) {
		return ErrLease
	}
	e.release(now)
	f.changed(e)
	return nil
}

// SetLeasePolicy は, 保持者の引き継ぎポリシーを変更する.
func (f *Fleet) SetLeasePolicy(id, leaseID string, policy pb.LeasePolicy) error {
	if !validPolicy(policy) {
		return ErrLeasePolicy
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.lookup(id)
	if err != nil {
		return err
	}
	now := time.Now()
	e.expire(now)
	if !e.validLease(leaseID) {
		return ErrLease
	}
	if e.state.Lease.Policy == policy {
		return nil
	}
	e.state.Lease.Policy = policy
	switch policy {
	case allow:
		e.finishRequest(nil, true, now)
	case lock:
		e.finishRequest(ErrLeaseLocked, false, now)
	}
	f.changed(e)
	return nil
}

// AnswerLeaseRequest は, 現在の保持者が保留中の要求を許可または拒否する.
func (f *Fleet) AnswerLeaseRequest(id, leaseID, requestID string, accept bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.lookup(id)
	if err != nil {
		return err
	}
	now := time.Now()
	e.expire(now)
	if !e.validLease(leaseID) {
		return ErrLease
	}
	if e.pending == nil || e.state.PendingLeaseRequest.RequestId != requestID {
		return ErrNotFound
	}
	e.finishRequest(ErrLeaseDenied, accept, now)
	f.changed(e)
	return nil
}

// KeepAlive は, 現在の保持者の生存を知らせる.
func (f *Fleet) KeepAlive(id, leaseID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.lookup(id)
	if err != nil {
		return err
	}
	now := time.Now()
	e.expire(now)
	if !e.validLease(leaseID) {
		return ErrLease
	}
	e.leaseExpires = now.Add(leaseTimeout)
	e.signalLease()
	return nil
}

// SendRC は, 操縦権を持つクライアントの RC を更新する. 保持者の生存の合図も兼ねる.
func (f *Fleet) SendRC(id, leaseID string, rc driver.RC) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.lookup(id)
	if err != nil {
		return err
	}
	now := time.Now()
	e.expire(now)
	if !e.validLease(leaseID) {
		return ErrLease
	}
	e.leaseExpires = now.Add(leaseTimeout)
	e.signalLease()
	if e.state.FlightState == takingOff || e.state.FlightState == flying {
		e.normal = rcSlot{rc: rc.Clamp(), expires: now.Add(rcTimeout)}
		if !e.state.OverrideActive {
			e.applyRC(now)
		}
	}
	return nil
}

// OverrideRC は, 衝突回避の操作を通常の操作より優先する. 操縦権は移さない.
func (f *Fleet) OverrideRC(id string, rc driver.RC) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.lookup(id)
	if err != nil {
		return err
	}
	now := time.Now()
	e.expire(now)
	if e.state.FlightState != takingOff && e.state.FlightState != flying {
		return ErrFlight
	}
	e.override = rcSlot{rc: rc.Clamp(), expires: now.Add(overrideTimeout)}
	changed := !e.state.OverrideActive
	e.state.OverrideActive = true
	e.applyRC(now)
	e.signalLease()
	if changed {
		f.changed(e)
	}
	return nil
}

func (e *aircraft) applyRC(now time.Time) {
	slot := e.normal
	if now.Before(e.override.expires) {
		slot = e.override
	}
	e.control.SetRC(slot.rc, slot.expires.Sub(now))
}

// revoke は, 安全コマンドや機体の終了の時に, 保留中の要求も含めて操縦権を外す.
func (e *aircraft) revoke(now time.Time, reason error) {
	e.finishRequest(reason, false, now)
	e.state.Lease = nil
	e.leaseExpires = time.Time{}
	e.normal = rcSlot{}
	e.override = rcSlot{}
	e.state.OverrideActive = false
	e.applyRC(now)
	e.signalLease()
}

func (e *aircraft) signalLease() {
	select {
	case e.leaseWake <- struct{}{}:
	default:
	}
}

// expire は, fleet.mu の内側で期限を確かめる. 期限が切れた後はどの入力でも取り消せない.
func (e *aircraft) expire(now time.Time) {
	changed := false
	if e.pending != nil && !now.Before(e.pending.expires) {
		e.finishRequest(ErrLeaseTimeout, e.pending.takeOnTimeout, now)
		changed = true
	}
	if e.state.Lease != nil && !now.Before(e.leaseExpires) {
		e.release(now)
		changed = true
	}
	if e.state.OverrideActive && !now.Before(e.override.expires) {
		e.state.OverrideActive = false
		e.override = rcSlot{}
		e.applyRC(now)
		changed = true
	}
	if changed {
		e.fleet.changed(e)
	}
}

func (e *aircraft) runLease() {
	f := e.fleet
	for {
		f.mu.Lock()
		if e.closing {
			e.revoke(time.Now(), ErrClosed)
			f.mu.Unlock()
			return
		}
		e.expire(time.Now())
		next := e.leaseExpires
		if e.pending != nil && (next.IsZero() || e.pending.expires.Before(next)) {
			next = e.pending.expires
		}
		if expiry := e.override.expires; !expiry.IsZero() && (next.IsZero() || expiry.Before(next)) {
			next = expiry
		}
		f.mu.Unlock()
		var timer *time.Timer
		var due <-chan time.Time
		if !next.IsZero() {
			timer = time.NewTimer(time.Until(next))
			due = timer.C
		}
		select {
		case <-e.ctx.Done():
		case <-e.leaseWake:
		case <-due:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}
