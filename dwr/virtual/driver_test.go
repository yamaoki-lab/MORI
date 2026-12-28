package virtual

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/control"
	"github.com/yamaoki-lab/MORI/dwr/driver"
	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/telemetry"
)

type recordingSink struct {
	mu      sync.Mutex
	raw     []*dronev1alpha1.RawTelemetry
	video   []driver.AccessUnit
	cameras []string
	links   []driver.LinkState
	onState func(*dronev1alpha1.RawTelemetry)
}

func (s *recordingSink) Telemetry(raw *dronev1alpha1.RawTelemetry) {
	s.mu.Lock()
	s.raw = append(s.raw, raw)
	s.mu.Unlock()
	if s.onState != nil {
		s.onState(raw)
	}
}
func (s *recordingSink) VideoAccessUnit(camera string, au driver.AccessUnit) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.video = append(s.video, au)
	s.cameras = append(s.cameras, camera)
}
func (s *recordingSink) Link(state driver.LinkState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.links = append(s.links, state)
}

func (s *recordingSink) snapshot() ([]*dronev1alpha1.RawTelemetry, []driver.AccessUnit, []string, []driver.LinkState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.raw), slices.Clone(s.video), slices.Clone(s.cameras), slices.Clone(s.links)
}

func newDriver(t *testing.T) *Driver {
	t.Helper()
	d, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestTelemetryAxes(t *testing.T) {
	m := flyingModel(t)
	m.SetRC(driver.RC{Forward: 1})
	m.Step(250 * time.Millisecond)
	s := m.State()
	tel := telemetryState(s)
	near(t, tel.VelocityLocal.Z, s.VelocityMPS.Z, 1e-10)
	near(t, tel.VelocityBody.Z, s.VelocityMPS.Z*math.Cos(2*math.Asin(s.Attitude.X)), 1e-10)
	q := Quaternion{tel.Attitude.X, tel.Attitude.Y, tel.Attitude.Z, tel.Attitude.W}
	for _, tt := range []struct{ actual, want Vector3 }{
		{q.rotate(Vector3{tel.VelocityBody.X, tel.VelocityBody.Y, tel.VelocityBody.Z}), s.VelocityMPS},
		{q.rotate(Vector3{tel.Acceleration.X, tel.Acceleration.Y, tel.Acceleration.Z}).sub(Vector3{Y: gravity}), s.AccelerationMPS2},
	} {
		near(t, tt.actual.X, tt.want.X, 1e-10)
		near(t, tt.actual.Y, tt.want.Y, 1e-10)
		near(t, tt.actual.Z, tt.want.Z, 1e-10)
	}
	tel = telemetryState(State{
		Attitude: attitude(math.Pi/2, 0, 0), VelocityMPS: Vector3{X: -2},
		PositionM: Vector3{Y: 1.18}, GroundDistanceM: 1.23, BatteryPercent: 57.3, MotorTimeS: 12.9,
	})
	near(t, tel.GetHeightM(), 1.18, 1e-10)
	near(t, tel.GetGroundDistanceM(), 1.23, 1e-10)
	near(t, float64(tel.GetBatteryPercent()), 57, 1e-10)
	near(t, tel.GetMotorTimeS(), 12, 1e-10)
	near(t, tel.VelocityBody.Z, 2, 1e-10)
	near(t, tel.Acceleration.Y, gravity, 1e-10)
	m.Emergency()
	tel = telemetryState(m.State())
	near(t, tel.Acceleration.X, 0, 1e-10)
	near(t, tel.Acceleration.Y, 0, 1e-10)
	near(t, tel.Acceleration.Z, 0, 1e-10)
}

func TestTelemetryStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDriver(t)
		sink := &recordingSink{}
		if err := d.Start(t.Context(), sink); err != nil {
			t.Fatal(err)
		}
		defer d.Stop()
		_, _, _, links := sink.snapshot()
		if len(links) != 1 || links[0] != driver.LinkUp {
			t.Fatal("Start で LinkUp が届いていません.")
		}
		time.Sleep(2410 * time.Millisecond)
		synctest.Wait()
		raws, _, _, _ := sink.snapshot()
		if len(raws) != 24 {
			t.Fatalf("テレメトリの送出数が正しくありません: %d", len(raws))
		}
		if got := time.Duration(int64(d.State().At) - raws[len(raws)-1].ReceiveMonoNs); got != 10*time.Millisecond {
			t.Fatalf("真の状態の時刻とテレメトリの時刻が一致していません: %v", got)
		}
		for i, raw := range raws {
			tel, err := telemetry.Convert(raw)
			if err != nil || raw.Format != telemetry.FormatDWR.Name || raw.SchemaVersion != telemetry.FormatDWR.SchemaVersion ||
				tel.Attitude == nil || tel.VelocityBody == nil || tel.VelocityLocal == nil || tel.Acceleration == nil ||
				tel.HeightM == nil || tel.GroundDistanceM == nil || tel.BatteryPercent == nil || tel.MotorTimeS == nil {
				t.Fatalf("テレメトリが正しくありません: %+v, %v", raw, err)
			}
			near(t, tel.Acceleration.Y, gravity, 1e-10)
			near(t, tel.GetHeightM(), 0, 1e-10)
			near(t, tel.GetGroundDistanceM(), 0.05, 1e-10)
			near(t, tel.GetMotorTimeS(), 0, 1e-10)
			if i > 0 && time.Duration(raw.ReceiveMonoNs-raws[i-1].ReceiveMonoNs) != 100*time.Millisecond {
				t.Fatal("テレメトリの時刻間隔が正しくありません.")
			}
		}
		if err := d.SetTelemetryEnabled(false); err != nil {
			t.Fatal(err)
		}
		time.Sleep(310 * time.Millisecond)
		synctest.Wait()
		raws, _, _, links = sink.snapshot()
		if len(raws) != 24 || len(links) != 2 || links[1] != driver.LinkLost {
			t.Fatal("テレメトリの途絶を再現できませんでした.")
		}
		if err := d.SetTelemetryEnabled(true); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		raws, _, _, links = sink.snapshot()
		if len(raws) != 25 || len(links) != 3 || links[2] != driver.LinkUp {
			t.Fatal("テレメトリが再開しませんでした.")
		}
	})
}

func TestDriverCommands(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDriver(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := d.Start(ctx, nil); !errors.Is(err, context.Canceled) {
			t.Fatal("キャンセルされた Start が成功しました.")
		}
		if err := d.Takeoff(t.Context()); !errors.Is(err, ErrNotStarted) {
			t.Fatal("Start 前に命令を受け付けました.")
		}
		if err := d.Start(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		defer d.Stop()
		if err := d.Start(t.Context(), nil); !errors.Is(err, ErrStarted) {
			t.Fatal("2 回目の Start が成功しました.")
		}
		if err := d.Takeoff(ctx); !errors.Is(err, context.Canceled) || d.State().Phase != Grounded {
			t.Fatal("キャンセルされた離陸が実行されました.")
		}
		deadline, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if err := d.Takeoff(deadline); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("離陸の応答待ちが打ち切られませんでした: %v", err)
		}
		time.Sleep(2 * time.Second)
		if d.State().Phase != Flying {
			t.Fatal("応答待ち終了後に離陸しませんでした.")
		}
		deadline, cancel = context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		if err := d.Land(deadline); !errors.Is(err, context.DeadlineExceeded) || d.State().Phase != Landing {
			t.Fatal("応答待ち終了後も降下を継続していません.")
		}
		if err := d.Land(t.Context()); err != nil || d.State().Phase != Grounded || d.State().MotorsOn {
			t.Fatalf("再送した着陸が接地まで待っていません: %v", err)
		}
		if err := d.Land(t.Context()); !errors.Is(err, ErrFlightState) {
			t.Fatal("地上で着陸を受け付けました.")
		}
		wait := make(chan error, 1)
		go func() { wait <- d.Takeoff(t.Context()) }()
		time.Sleep(500 * time.Millisecond)
		if err := d.Emergency(); err != nil || d.State().MotorsOn {
			t.Fatal("離陸の途中で緊急停止できませんでした.")
		}
		if err := <-wait; !errors.Is(err, ErrSuperseded) {
			t.Fatalf("離陸の応答待ちが中断されませんでした: %v", err)
		}
		time.Sleep(time.Second)
		if d.State().Phase != Grounded {
			t.Fatal("緊急停止後に接地していません.")
		}
		go func() { wait <- d.Takeoff(t.Context()) }()
		time.Sleep(500 * time.Millisecond)
		if err := d.Land(t.Context()); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-wait:
			if !errors.Is(err, ErrSuperseded) || d.State().Phase != Grounded {
				t.Fatal("離陸中に着陸を割り込ませられませんでした.")
			}
		case <-time.After(time.Second):
			t.Fatal("着陸後も離陸の応答を待っています.")
		}
	})
}

func TestStopWaitsForSink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDriver(t)
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		sink := &recordingSink{onState: func(*dronev1alpha1.RawTelemetry) {
			once.Do(func() { close(entered) })
			<-release
		}}
		if err := d.Start(t.Context(), sink); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wait := make(chan error, 1)
		go func() { wait <- d.Takeoff(ctx) }()
		<-entered
		stopped := make(chan error, 1)
		go func() { stopped <- d.Stop() }()
		synctest.Wait()
		select {
		case <-stopped:
			close(release)
			t.Fatal("送出処理の終了前に Stop が戻りました.")
		default:
		}
		if err := d.SendRC(driver.RC{Up: 1}); !errors.Is(err, ErrNotStarted) {
			t.Error("Stop の処理中に RC を受け付けました.")
		}
		close(release)
		if err := <-stopped; err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-wait:
			if !errors.Is(err, ErrNotStarted) {
				t.Fatalf("応答待ちが終了しませんでした: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Stop の後も応答を待っています.")
		}
		s := d.State()
		raws, frames, _, _ := sink.snapshot()
		n, v := len(raws), len(frames)
		time.Sleep(time.Second)
		synctest.Wait()
		raws, frames, _, _ = sink.snapshot()
		if d.State() != s || len(raws) != n || len(frames) != v {
			t.Fatal("Stop の後も状態または送出が進みました.")
		}
		if err := d.Stop(); err != nil {
			t.Fatal(err)
		}
		if err := d.SendRC(driver.RC{Up: 1}); !errors.Is(err, ErrNotStarted) {
			t.Fatal("Stop の後に RC を受け付けました.")
		}
	})
}

// noLandReply は, 着陸の応答が失われる場合を再現する.
type noLandReply struct {
	*Driver
	rcCalls atomic.Int64
}

func (d *noLandReply) Land(ctx context.Context) error {
	if err := d.Driver.Land(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func (d *noLandReply) SendRC(rc driver.RC) error {
	d.rcCalls.Add(1)
	return d.Driver.SendRC(rc)
}

func TestControlIntegration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &noLandReply{Driver: newDriver(t)}
		c := control.New(d, nil)
		defer c.Stop()
		sink := &recordingSink{onState: func(raw *dronev1alpha1.RawTelemetry) {
			tel, err := telemetry.Convert(raw)
			if err != nil {
				t.Error(err)
				return
			}
			c.ObserveTelemetry(tel)
		}}
		if err := d.Start(t.Context(), sink); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		if err := c.Takeoff(ctx); err != nil {
			t.Fatal(err)
		}
		if err := c.SendRC(driver.RC{Forward: 1}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(400 * time.Millisecond)
		if d.State().PositionM.Z <= 0 || d.State().VelocityMPS.Z <= 0.5 {
			t.Fatal("RC が機体の運動に反映されていません.")
		}
		time.Sleep(2 * time.Second)
		if d.State().VelocityMPS.Z > 0.01 {
			t.Fatal("RC の有効期限が切れても停止しませんでした.")
		}
		if err := c.Land(ctx); err != nil || d.State().Phase != Grounded || d.State().MotorsOn {
			t.Fatalf("テレメトリによる着陸の判定が成功しませんでした: %v", err)
		}
		synctest.Wait()
		count := d.rcCalls.Load()
		c.SendRC(driver.RC{Up: 1})
		time.Sleep(2 * time.Second)
		if d.rcCalls.Load() != count {
			t.Fatal("着陸後に RC が送られています.")
		}
		if err := c.Takeoff(ctx); err != nil {
			t.Fatal(err)
		}
		if err := c.Emergency(); err != nil || d.State().MotorsOn {
			t.Fatal("緊急停止でモータが停止しませんでした.")
		}
		time.Sleep(2 * time.Second)
		if d.State().Phase != Grounded {
			t.Fatal("緊急停止後に接地していません.")
		}
	})
}
