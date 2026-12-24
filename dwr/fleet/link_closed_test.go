package fleet

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/virtual"
)

type closingLinkDriver struct {
	*virtual.Driver
	starts, landCalls, rcCalls atomic.Int32
}

func (d *closingLinkDriver) Start(ctx context.Context, sink driver.Sink) error {
	d.starts.Add(1)
	return d.Driver.Start(ctx, sink)
}

func (d *closingLinkDriver) Land(ctx context.Context) error {
	d.landCalls.Add(1)
	err := d.Driver.Land(ctx)
	if err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func (d *closingLinkDriver) SendRC(rc driver.RC) error {
	d.rcCalls.Add(1)
	return d.Driver.SendRC(rc)
}

func TestLinkClosedEndsFlight(t *testing.T) {
	for _, mode := range []string{"削除", "再接続"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := New(Options{})
				defer f.Close()
				var d *closingLinkDriver
				f.build = func(cfg *pb.DroneConfig) (driver.Driver, *pb.DroneConfig, error) {
					v, normalized, err := buildDriver(cfg)
					if err != nil {
						return nil, nil, err
					}
					d = &closingLinkDriver{Driver: v.(*virtual.Driver)}
					return d, normalized, nil
				}
				a, err := f.CreateDrone(virtualConfig(), "")
				if err != nil {
					t.Fatal(err)
				}
				id := a.Id
				synctest.Wait()
				launch(t, f, id, lock)
				if err := d.SetTelemetryEnabled(false); err != nil {
					t.Fatal(err)
				}
				time.Sleep(100 * time.Millisecond)
				synctest.Wait()
				if get(t, f, id).FlightState != landing || d.landCalls.Load() == 0 {
					t.Fatal("通信の途絶で自動着陸を始めませんでした")
				}
				if err := f.DeleteDrone(id); !errors.Is(err, ErrFlight) {
					t.Fatalf("着陸中の削除の結果は %v でした", err)
				}
				// 仮想機で, 通信終了後の機体側の安全動作を再現する.
				if err := d.Driver.Emergency(); err != nil {
					t.Fatal(err)
				}
				e := f.entries[id]
				e.Link(driver.LinkClosed)
				e.Link(driver.LinkUp) // 同じ通信から遅れて通知が来ても, 新しい Start まで受け入れない.
				synctest.Wait()
				if state := get(t, f, id); state.FlightState != grounded || state.ConnectionState != lost {
					t.Fatalf("通信終了後の状態は %v でした", state)
				}
				if mode == "削除" {
					if err := f.DeleteDrone(id); err != nil {
						t.Fatal(err)
					}
					return
				}
				landCount, rcCount := d.landCalls.Load(), d.rcCalls.Load()
				time.Sleep(2048 * time.Millisecond)
				synctest.Wait()
				if d.landCalls.Load() != landCount || d.rcCalls.Load() != rcCount || d.starts.Load() != 1 {
					t.Fatal("古い通信に再送したか, 接続し直すまでの猶予を守りませんでした")
				}
				time.Sleep(2200 * time.Millisecond)
				synctest.Wait()
				if state := get(t, f, id); state.ConnectionState != connected || state.FlightState != grounded || d.starts.Load() != 2 {
					t.Fatalf("通信の再開後は %v, Start は %d 回でした", state, d.starts.Load())
				}
				if state := d.State(); state.Phase != virtual.Grounded {
					t.Fatalf("再接続後の仮想機は %v でした", state.Phase)
				}
				lease := acquire(t, f, id, "pilot", lock)
				if err := f.Takeoff(t.Context(), id, lease.LeaseId); err != nil {
					t.Fatal(err)
				}
				time.Sleep(3 * time.Second)
				synctest.Wait()
				if state := get(t, f, id); state.FlightState != flying {
					t.Fatalf("再接続後の離陸で fleet は %v, 仮想機は %v でした", state, d.State().Phase)
				}
			})
		})
	}
}
