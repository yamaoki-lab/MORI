package fleet

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/tello"
	"github.com/yamaoki-lab/MORI/dwr/tello/tellotest"
	"github.com/yamaoki-lab/MORI/dwr/virtual"
)

func launch(t *testing.T, f *Fleet, id string, policy pb.LeasePolicy) *pb.Lease {
	t.Helper()
	l := acquire(t, f, id, "pilot", policy)
	if err := f.Takeoff(t.Context(), id, "wrong"); !errors.Is(err, ErrLease) {
		t.Fatalf("操縦権のない離陸の結果は %v でした", err)
	}
	if err := f.Takeoff(t.Context(), id, l.LeaseId); err != nil {
		t.Fatal(err)
	}
	if get(t, f, id).FlightState != takingOff {
		t.Fatal("離陸中になりませんでした")
	}
	time.Sleep(2 * time.Second)
	synctest.Wait()
	if get(t, f, id).FlightState != flying {
		t.Fatal("飛行中になりませんでした")
	}
	return l
}

func TestVirtualFlightSafety(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		a, d := createVirtual(t, f, "")
		id := a.Id
		watch, done := f.WatchDrones()
		defer done()
		initial := (<-watch).GetSnapshot().GetDrones()
		if len(initial) != 1 || initial[0].FlightState != grounded {
			t.Fatalf("最初の一覧は %v でした", initial)
		}
		l := launch(t, f, id, ask)
		if err := f.DeleteDrone(id); !errors.Is(err, ErrFlight) {
			t.Fatalf("飛行中の削除結果は %v でした", err)
		}
		cfg := virtualConfig()
		cfg.GetVirtual().TelemetryInterval = durationpb.New(50 * time.Millisecond)
		if _, err := f.UpdateDroneConfig(id, cfg); !errors.Is(err, ErrFlight) {
			t.Fatalf("飛行中の再設定結果は %v でした", err)
		}
		pending := requestLease(t, f, t.Context(), id, true)
		if err := f.OverrideRC(id, driver.RC{Z: 1}); err != nil {
			t.Fatal(err)
		}
		if err := f.Land(id); err != nil {
			t.Fatal(err)
		}
		if state := get(t, f, id); state.Lease != nil || state.PendingLeaseRequest != nil || state.OverrideActive || state.FlightState != landing {
			t.Fatalf("着陸時の状態は %v でした", state)
		}
		if r := leaseAnswer(t, pending); !errors.Is(r.err, ErrLease) {
			t.Fatalf("着陸中のリース要求結果は %v でした", r)
		}
		if err := f.SendRC(id, l.LeaseId, driver.RC{Z: 1}); !errors.Is(err, ErrLease) {
			t.Fatalf("着陸中の RC の結果は %v でした", err)
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if get(t, f, id).FlightState != grounded || d.State().MotorsOn {
			t.Fatal("テレメトリによる着陸確認ができませんでした")
		}
		l = launch(t, f, id, lock)
		if err := f.OverrideRC(id, driver.RC{Y: 1}); err != nil {
			t.Fatal(err)
		}
		if err := f.Emergency(id); err != nil {
			t.Fatal(err)
		}
		if state := get(t, f, id); state.Lease != nil || state.OverrideActive || state.FlightState != stopped || d.State().MotorsOn {
			t.Fatalf("緊急停止時の状態は %v でした", state)
		}
		if err := f.SendRC(id, l.LeaseId, driver.RC{Y: 1}); !errors.Is(err, ErrLease) {
			t.Fatalf("緊急停止後に RC を送れました: %v", err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if get(t, f, id).FlightState != stopped {
			t.Fatal("緊急停止後のモータ停止の判断が早すぎました")
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if get(t, f, id).FlightState != grounded {
			t.Fatal("緊急停止後の接地を確認できませんでした")
		}
		phases := map[pb.FlightState]bool{}
		var requested, overridden bool
		for len(watch) > 0 {
			state := (<-watch).GetDrone()
			if state.Id != id {
				t.Fatal("監視に不明な機体が含まれました")
			}
			phases[state.FlightState] = true
			requested = requested || state.PendingLeaseRequest != nil
			overridden = overridden || state.OverrideActive
			if state.Lease != nil && state.Lease.LeaseId != "" {
				t.Fatal("監視に操縦権 ID が含まれました")
			}
		}
		for _, phase := range []pb.FlightState{grounded, takingOff, flying, landing, stopped} {
			if !phases[phase] {
				t.Errorf("監視に %v の通知がありませんでした", phase)
			}
		}
		if !requested || !overridden {
			t.Fatal("要求または上書きの通知がありませんでした")
		}
	})
}

func TestFlightLinkLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		a, d := createVirtual(t, f, "")
		id := a.Id
		launch(t, f, id, lock)
		if err := d.SetTelemetryEnabled(false); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		if state := get(t, f, id); state.ConnectionState != lost || state.FlightState != landing || state.Lease != nil {
			t.Fatalf("飛行中に通信が途絶えた時の状態は %v でした", state)
		}
		if d.State().Phase != virtual.Landing {
			t.Fatal("途絶後すぐに着陸が始まりませんでした")
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if state := get(t, f, id); state.ConnectionState != lost || state.FlightState != landing || d.State().Phase != virtual.Grounded {
			t.Fatalf("テレメトリなしの着陸状態は %v でした", state)
		}
		if err := d.SetTelemetryEnabled(true); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		if get(t, f, id).FlightState != landing {
			t.Fatal("状態が 1 回戻っただけで着陸が確認されました")
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if state := get(t, f, id); state.ConnectionState != connected || state.FlightState != grounded {
			t.Fatalf("状態の回復後は %v でした", state)
		}
	})
}

type recordingDriver struct {
	*virtual.Driver
	mu   sync.Mutex
	last driver.RC
}

func (d *recordingDriver) SendRC(rc driver.RC) error {
	d.mu.Lock()
	d.last = rc
	d.mu.Unlock()
	return d.Driver.SendRC(rc)
}
func (d *recordingDriver) lastRC() driver.RC { d.mu.Lock(); defer d.mu.Unlock(); return d.last }

func TestOverrideExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		var d *recordingDriver
		f.build = func(cfg *pb.DroneConfig) (driver.Driver, *pb.DroneConfig, error) {
			v, n, err := buildDriver(cfg)
			if err != nil {
				return nil, nil, err
			}
			d = &recordingDriver{Driver: v.(*virtual.Driver)}
			return d, n, nil
		}
		a, err := f.CreateDrone(virtualConfig(), "")
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		id := a.Id
		l := launch(t, f, id, lock)
		normal, override := driver.RC{Z: 1}, driver.RC{X: 1}
		if err := f.SendRC(id, l.LeaseId, normal); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if d.lastRC() != normal {
			t.Fatal("保持者の RC が届きませんでした")
		}
		if err := f.OverrideRC(id, override); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if d.lastRC() != override || !get(t, f, id).OverrideActive {
			t.Fatal("上書きが反映されませんでした")
		}
		time.Sleep(400 * time.Millisecond)
		if err := f.OverrideRC(id, override); err != nil {
			t.Fatal(err)
		}
		time.Sleep(400 * time.Millisecond)
		normal = driver.RC{Z: -1}
		if err := f.SendRC(id, l.LeaseId, normal); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if d.lastRC() != override {
			t.Fatal("通常 RC が上書きより優先されました")
		}
		time.Sleep(111 * time.Millisecond)
		synctest.Wait()
		if !get(t, f, id).OverrideActive || d.lastRC() != override {
			t.Fatal("上書きの終了が早すぎました")
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if get(t, f, id).OverrideActive || d.lastRC() != normal {
			t.Fatal("上書きの期限が切れても通常の RC に戻りませんでした")
		}
		if err := f.OverrideRC(id, override); err != nil {
			t.Fatal(err)
		}
		time.Sleep(512 * time.Millisecond)
		synctest.Wait()
		if get(t, f, id).OverrideActive || d.lastRC() != (driver.RC{}) {
			t.Fatal("期限の切れた通常 RC に戻りました")
		}
		if err := f.SendRC(id, l.LeaseId, normal); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if err := f.ReleaseLease(id, l.LeaseId); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if d.lastRC() != (driver.RC{}) || get(t, f, id).Lease != nil {
			t.Fatal("操縦権の解放でホバリングしませんでした")
		}
		l = acquire(t, f, id, "new", lock)
		if err := f.SendRC(id, l.LeaseId, normal); err != nil {
			t.Fatal(err)
		}
		time.Sleep(4096 * time.Millisecond)
		synctest.Wait()
		if d.lastRC() != (driver.RC{}) || get(t, f, id).Lease != nil {
			t.Fatal("保持者の期限切れでホバリングしませんでした")
		}
	})
}

func freePort(t *testing.T) string {
	t.Helper()
	c, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := c.LocalAddr().String()
	c.Close()
	return addr
}
func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !condition(); {
		if time.Now().After(deadline) {
			t.Fatal("状態の変更を 5 秒以内に確認できませんでした")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestTelloFleet(t *testing.T) {
	s := tellotest.NewServer(t)
	f := New(Options{})
	defer f.Close()
	stateAddr, videoAddr := freePort(t), freePort(t)
	state, err := net.ResolveUDPAddr("udp4", stateAddr)
	if err != nil {
		t.Fatal(err)
	}
	f.build = func(cfg *pb.DroneConfig) (driver.Driver, *pb.DroneConfig, error) {
		return tello.New(tello.Config{Addr: s.Addr(), StateAddr: stateAddr, VideoAddr: videoAddr}), cfg, nil
	}
	s.Script("command", "", "ok")
	a, err := f.CreateDrone(telloConfig(), "")
	if err != nil {
		t.Fatal(err)
	}
	id := a.Id
	l := acquire(t, f, id, "pilot", lock)
	s.Wait(t, "command", 1)
	if err := f.Takeoff(t.Context(), id, l.LeaseId); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("接続前の離陸結果は %v でした", err)
	}
	s.SendState(t, state, "tof:10;time:0;")
	waitFor(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.entries[id].linkUp })
	if get(t, f, id).ConnectionState == connected {
		t.Fatal("command の応答なしに接続されました")
	}
	if err := f.Takeoff(t.Context(), id, l.LeaseId); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("command の応答前の離陸結果は %v でした", err)
	}
	s.Wait(t, "command", 2)
	s.Wait(t, "streamon", 1)
	s.SendState(t, state, "tof:10;time:0;")
	waitFor(t, func() bool { return get(t, f, id).ConnectionState == connected })
	if err := f.Takeoff(t.Context(), id, l.LeaseId); err != nil {
		t.Fatal(err)
	}
	s.Wait(t, "takeoff", 1)
	waitFor(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.entries[id].takeoffFinished })
	if get(t, f, id).FlightState != takingOff {
		t.Fatal("離陸の応答だけで飛行中になりました")
	}
	s.SendState(t, state, "tof:80;time:1;h:80;")
	waitFor(t, func() bool { return get(t, f, id).FlightState == flying })
	s.Wait(t, "land", 1)
	if state := get(t, f, id); state.ConnectionState != lost || state.FlightState != landing || state.Lease != nil {
		t.Fatalf("途絶時の状態は %v でした", state)
	}
	if err := f.Emergency(id); err != nil {
		t.Fatal(err)
	}
	s.Wait(t, "emergency", 1)
}

func TestTelloNoState(t *testing.T) {
	s := tellotest.NewServer(t)
	f := New(Options{})
	defer f.Close()
	f.build = func(cfg *pb.DroneConfig) (driver.Driver, *pb.DroneConfig, error) {
		return tello.New(tello.Config{Addr: s.Addr(), StateAddr: "127.0.0.1:0", VideoAddr: "127.0.0.1:0"}), cfg, nil
	}
	a, err := f.CreateDrone(telloConfig(), "")
	if err != nil {
		t.Fatal(err)
	}
	s.Wait(t, "streamon", 1)
	waitFor(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.entries[a.Id].sdkReady })
	l := acquire(t, f, a.Id, "pilot", lock)
	if get(t, f, a.Id).ConnectionState == connected {
		t.Fatal("状態が一度も届かずに接続されました")
	}
	if err := f.Takeoff(t.Context(), a.Id, l.LeaseId); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("状態を受信していない時の離陸結果は %v でした", err)
	}
	if err := f.Emergency(a.Id); err != nil {
		t.Fatal(err)
	}
	s.Wait(t, "emergency", 1)
	if state := get(t, f, a.Id); state.Lease != nil || state.FlightState != stopped {
		t.Fatalf("接続前の緊急停止の状態が %v でした", state)
	}
}

type landContextDriver struct {
	recordingDriver
	attemptMu    sync.Mutex
	landAttempts []context.Context
}

func (d *landContextDriver) Land(ctx context.Context) error {
	d.attemptMu.Lock()
	d.landAttempts = append(d.landAttempts, ctx)
	d.attemptMu.Unlock()
	<-ctx.Done()
	return ctx.Err()
}

func (d *landContextDriver) attempts() []context.Context {
	d.attemptMu.Lock()
	defer d.attemptMu.Unlock()
	return slices.Clone(d.landAttempts)
}

// createLandContextDrone は, 各着陸試行の ctx を記録する仮想機を登録する.
func createLandContextDrone(t *testing.T, f *Fleet) (*pb.Drone, *landContextDriver) {
	t.Helper()
	var d *landContextDriver
	f.build = func(cfg *pb.DroneConfig) (driver.Driver, *pb.DroneConfig, error) {
		v, n, err := buildDriver(cfg)
		if err != nil {
			return nil, nil, err
		}
		d = &landContextDriver{recordingDriver: recordingDriver{Driver: v.(*virtual.Driver)}}
		return d, n, nil
	}
	a, err := f.CreateDrone(virtualConfig(), "")
	if err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	return a, d
}

func TestCloseSendsNeutralRC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		a, d := createLandContextDrone(t, f)
		l := launch(t, f, a.Id, lock)
		rc := driver.RC{Z: 1}
		if err := f.SendRC(a.Id, l.LeaseId, rc); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if d.lastRC() != rc {
			t.Fatal("保持者の RC が届きませんでした")
		}
		// Close 時点では飛行中であるため, 新しい着陸を始めずに最後の RC を 0 にする.
		f.Close()
		if d.lastRC() != (driver.RC{}) || len(d.attempts()) != 0 {
			t.Fatalf("Close 後の RC は %v, 着陸は %d 回でした", d.lastRC(), len(d.attempts()))
		}
	})
}

func TestLandUsesFreshAttemptContexts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		a, d := createLandContextDrone(t, f)
		l := acquire(t, f, a.Id, "pilot", lock)
		request, cancel := context.WithCancel(t.Context())
		if err := f.Takeoff(request, a.Id, l.LeaseId); err != nil {
			cancel()
			t.Fatal(err)
		}
		cancel()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if get(t, f, a.Id).FlightState != flying {
			t.Fatal("要求の取り消し後に離陸が完了しませんでした")
		}
		start := time.Now()
		if err := f.Land(a.Id); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		first := d.attempts()
		if len(first) != 1 || first[0].Err() != nil {
			t.Fatal("最初の着陸に有効な ctx が渡りませんでした")
		}
		if err := f.Land(a.Id); err != nil {
			t.Fatalf("着陸中の 2 回目の要求の結果は %v でした", err)
		}
		time.Sleep(1024 * time.Millisecond)
		synctest.Wait()
		attempts := d.attempts()
		if len(attempts) != 2 || attempts[1].Err() != nil || !errors.Is(attempts[0].Err(), context.DeadlineExceeded) {
			t.Fatal("着陸の再送に新しい ctx が渡りませんでした")
		}
		for i, attempt := range attempts {
			if deadline, ok := attempt.Deadline(); !ok || !deadline.Equal(start.Add(time.Duration(i+1)*1024*time.Millisecond)) {
				t.Fatalf("着陸 %d 回目の期限は %v でした", i+1, deadline)
			}
		}
		f.Close()
		if !errors.Is(attempts[1].Err(), context.Canceled) {
			t.Fatal("Close 後も着陸の応答を待っていました")
		}
	})
}
