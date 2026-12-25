package fleet

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
)

func acquire(t *testing.T, f *Fleet, id, name string, policy pb.LeasePolicy) *pb.Lease {
	t.Helper()
	lease, err := f.AcquireLease(t.Context(), id, name, policy, false)
	if err != nil {
		t.Fatal(err)
	}
	return lease
}
func requestLease(t *testing.T, f *Fleet, ctx context.Context, id string, take bool) <-chan leaseResult {
	t.Helper()
	ch := make(chan leaseResult, 1)
	go func() { l, err := f.AcquireLease(ctx, id, "requester", allow, take); ch <- leaseResult{l, err} }()
	synctest.Wait()
	if get(t, f, id).PendingLeaseRequest == nil {
		t.Fatal("保留中の要求がありませんでした")
	}
	return ch
}
func leaseAnswer(t *testing.T, ch <-chan leaseResult) leaseResult {
	t.Helper()
	synctest.Wait()
	select {
	case r := <-ch:
		return r
	default:
		t.Fatal("操縦権要求が終了しませんでした")
		return leaseResult{}
	}
}

func TestLeasePolicies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		a, _ := createVirtual(t, f, "")
		id := a.Id
		owner := acquire(t, f, id, "first", lock)
		if _, err := f.AcquireLease(t.Context(), id, "other", allow, true); !errors.Is(err, ErrLeaseLocked) {
			t.Fatalf("ロックされた操縦権の取得結果は %v でした", err)
		}
		if err := f.SetLeasePolicy(id, owner.LeaseId, allow); err != nil {
			t.Fatal(err)
		}
		before := time.Now()
		owner2 := acquire(t, f, id, "second", ask)
		if !time.Now().Equal(before) {
			t.Fatal("allow の引き継ぎで待たされました")
		}
		if owner2.LeaseId == owner.LeaseId || !errors.Is(f.KeepAlive(id, owner.LeaseId), ErrLease) {
			t.Fatal("前の保持者が操作できます")
		}
		if state := get(t, f, id); state.Lease.LeaseId != "" || state.Lease.HolderName != "second" {
			t.Fatalf("公開状態が %v でした", state)
		}
		watch, done := f.WatchDrones()
		defer done()
		snapshot := (<-watch).GetSnapshot().GetDrones()
		if len(snapshot) != 1 || snapshot[0].GetLease().GetHolderName() != "second" || snapshot[0].GetLease().GetLeaseId() != "" {
			t.Fatalf("初期一覧で公開したリース情報は %v でした", snapshot)
		}
		request := requestLease(t, f, t.Context(), id, true)
		req := get(t, f, id).PendingLeaseRequest
		if err := f.AnswerLeaseRequest(id, owner.LeaseId, req.RequestId, true); !errors.Is(err, ErrLease) {
			t.Fatalf("前の保持者の回答結果は %v でした", err)
		}
		if err := f.AnswerLeaseRequest(id, owner2.LeaseId, "wrong", true); !errors.Is(err, ErrNotFound) {
			t.Fatalf("不明な要求の回答結果は %v でした", err)
		}
		if err := f.AnswerLeaseRequest(id, owner2.LeaseId, req.RequestId, false); err != nil {
			t.Fatal(err)
		}
		if r := leaseAnswer(t, request); !errors.Is(r.err, ErrLeaseDenied) {
			t.Fatalf("拒否の結果は %v でした", r)
		}
		request = requestLease(t, f, t.Context(), id, false)
		req = get(t, f, id).PendingLeaseRequest
		if err := f.AnswerLeaseRequest(id, owner2.LeaseId, req.RequestId, true); err != nil {
			t.Fatal(err)
		}
		r := leaseAnswer(t, request)
		if r.err != nil || r.lease.LeaseId == owner2.LeaseId || r.lease.HolderName != "requester" {
			t.Fatalf("許可の結果は %v でした", r)
		}
		if err := f.ReleaseLease(id, r.lease.LeaseId); err != nil {
			t.Fatal(err)
		}
		if get(t, f, id).Lease != nil || get(t, f, id).PendingLeaseRequest != nil {
			t.Fatal("操縦権が解放されませんでした")
		}
	})
}

func TestAskTimeout(t *testing.T) {
	for _, take := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := New(Options{})
			defer f.Close()
			a, _ := createVirtual(t, f, "")
			id := a.Id
			owner := acquire(t, f, id, "owner", ask)
			request := requestLease(t, f, t.Context(), id, take)
			for range 2 {
				time.Sleep(4095 * time.Millisecond)
				if err := f.KeepAlive(id, owner.LeaseId); err != nil {
					t.Fatal(err)
				}
			}
			time.Sleep(time.Millisecond)
			synctest.Wait()
			select {
			case <-request:
				t.Fatal("要求が 8191 ms までに終了しました")
			default:
			}
			time.Sleep(time.Millisecond)
			result := leaseAnswer(t, request)
			if take {
				if result.err != nil || result.lease.HolderName != "requester" {
					t.Fatalf("時間切れの引き継ぎ結果は %v でした", result)
				}
			} else if !errors.Is(result.err, ErrLeaseTimeout) || get(t, f, id).Lease.HolderName != "owner" {
				t.Fatalf("時間切れの結果は %v でした", result)
			}
		})
	}
}

func TestLeaseExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		a, _ := createVirtual(t, f, "")
		id := a.Id
		lease := acquire(t, f, id, "owner", lock)
		time.Sleep(4095 * time.Millisecond)
		if err := f.SendRC(id, lease.LeaseId, driver.RC{}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(4095 * time.Millisecond)
		if err := f.KeepAlive(id, lease.LeaseId); err != nil {
			t.Fatal(err)
		}
		time.Sleep(4095 * time.Millisecond)
		synctest.Wait()
		if get(t, f, id).Lease == nil {
			t.Fatal("期限より前に操縦権が失われました")
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if get(t, f, id).Lease != nil {
			t.Fatal("期限が切れても操縦権が保持されています")
		}
		if err := f.SendRC(id, lease.LeaseId, driver.RC{}); !errors.Is(err, ErrLease) {
			t.Fatalf("期限切れの操作結果が %v でした", err)
		}
	})
}

func TestAskCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		a, _ := createVirtual(t, f, "")
		id := a.Id
		owner := acquire(t, f, id, "owner", ask)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		request := requestLease(t, f, ctx, id, true)
		cancel()
		r := leaseAnswer(t, request)
		if !errors.Is(r.err, context.Canceled) || get(t, f, id).PendingLeaseRequest != nil {
			t.Fatalf("要求を取り消せませんでした: %v", r)
		}
		request = requestLease(t, f, t.Context(), id, false)
		if err := f.ReleaseLease(id, owner.LeaseId); err != nil {
			t.Fatal(err)
		}
		if r := leaseAnswer(t, request); r.err != nil || r.lease.HolderName != "requester" {
			t.Fatalf("空いた操縦権の引き継ぎが %v でした", r)
		}
	})
}

func TestLeasePolicyChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		a, _ := createVirtual(t, f, "")
		id := a.Id
		watch, done := f.WatchDrones()
		defer done()
		<-watch
		owner := acquire(t, f, id, "owner", ask)
		if ev := <-watch; ev.GetDrone().Lease.Policy != ask || ev.GetDrone().Lease.LeaseId != "" {
			t.Fatalf("取得の通知が %v でした", ev)
		}
		request := requestLease(t, f, t.Context(), id, true)
		if ev := <-watch; ev.GetDrone().PendingLeaseRequest == nil {
			t.Fatalf("要求の通知が %v でした", ev)
		}
		if err := f.SetLeasePolicy(id, owner.LeaseId, lock); err != nil {
			t.Fatal(err)
		}
		if r := leaseAnswer(t, request); !errors.Is(r.err, ErrLeaseLocked) {
			t.Fatalf("ロックへの変更の結果が %v でした", r)
		}
		if ev := <-watch; ev.GetDrone().Lease.Policy != lock || ev.GetDrone().PendingLeaseRequest != nil {
			t.Fatalf("ロックへの変更の通知が %v でした", ev)
		}
		if err := f.SetLeasePolicy(id, owner.LeaseId, ask); err != nil {
			t.Fatal(err)
		}
		if ev := <-watch; ev.GetDrone().Lease.Policy != ask {
			t.Fatalf("ask への変更の通知が %v でした", ev)
		}
		request = requestLease(t, f, t.Context(), id, false)
		<-watch
		if err := f.SetLeasePolicy(id, owner.LeaseId, allow); err != nil {
			t.Fatal(err)
		}
		if r := leaseAnswer(t, request); r.err != nil || r.lease.HolderName != "requester" {
			t.Fatalf("allow への変更の結果が %v でした", r)
		}
		if ev := <-watch; ev.GetDrone().Lease.HolderName != "requester" || ev.GetDrone().PendingLeaseRequest != nil {
			t.Fatalf("引き継ぎの通知が %v でした", ev)
		}
	})
}
