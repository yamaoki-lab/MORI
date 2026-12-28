package fleet

import (
	"errors"
	"regexp"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/virtual"
)

func createVirtual(t *testing.T, f *Fleet, name string) (*pb.Drone, *virtual.Driver) {
	t.Helper()
	state, err := f.CreateDrone(virtualConfig(), name)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	f.mu.Lock()
	d := f.entries[state.Id].driver.(*virtual.Driver)
	f.mu.Unlock()
	return state, d
}

func get(t *testing.T, f *Fleet, id string) *pb.Drone {
	t.Helper()
	state, err := f.GetDrone(id)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestFleetManagement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{Prefix: "/dwr/"})
		defer f.Close()
		watch, stop := f.WatchDrones()
		defer stop()
		a, _ := createVirtual(t, f, "first")
		b, _ := createVirtual(t, f, "second")
		if a.Id != "virtual-1" || b.Id != "virtual-2" || a.GenerationId == b.GenerationId || !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(a.GenerationId) {
			t.Fatalf("機体 ID と世代 ID が正しくありません: %v, %v", a, b)
		}
		if a.Endpoints.TelemetryPath != "/dwr/drones/virtual-1/telemetry" || len(a.Cameras) != 1 || a.Cameras[0].Id != "front" {
			t.Fatalf("配信先が正しくありません: %v", a)
		}
		list := f.ListDrones()
		if len(list) != 2 || list[0].Id != a.Id || list[1].Id != b.Id || list[0].ConnectionState != connected {
			t.Fatalf("機体の一覧が %v でした", list)
		}
		list[0].DisplayName = "changed"
		if get(t, f, a.Id).DisplayName != "first" {
			t.Fatal("一覧の変更が内部状態に影響しました")
		}
		first := <-watch
		if first.GetDrone().Id != a.Id || first.GetDrone().ConnectionState != connecting {
			t.Fatalf("追加の通知が %v でした", first)
		}
		if second := <-watch; second.GetDrone().ConnectionState != connected {
			t.Fatalf("接続の通知が %v でした", second)
		}
		initial, done := f.WatchDrones()
		defer done()
		if (<-initial).GetDrone().Id != a.Id || (<-initial).GetDrone().Id != b.Id {
			t.Fatal("最初の一覧の順番が正しくありません")
		}
		cfg := virtualConfig()
		cfg.GetVirtual().TelemetryInterval = durationpb.New(20 * time.Millisecond)
		updated, err := f.UpdateDroneConfig(a.Id, cfg)
		if err != nil || updated.Id != a.Id || updated.GenerationId == a.GenerationId {
			t.Fatalf("再設定の結果が %v, %v でした", updated, err)
		}
		if err := f.DeleteDrone(b.Id); err != nil {
			t.Fatal(err)
		}
		if _, err := f.GetDrone(b.Id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("削除された機体の取得結果が %v でした", err)
		}
		c, _ := createVirtual(t, f, "third")
		if c.Id != "virtual-3" {
			t.Fatalf("機体 ID が再利用されました: %s", c.Id)
		}
		found := false
		for len(watch) > 0 {
			ev := <-watch
			if ev.GetRemovedId() == b.Id {
				found = true
			}
		}
		if !found {
			t.Fatal("削除の通知がありませんでした")
		}
	})
}

func TestTelloCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		// ポートを使わずに上限だけを確かめるため, Tello の設定を仮想機へ渡す.
		f.build = func(cfg *pb.DroneConfig) (driver.Driver, *pb.DroneConfig, error) {
			d, err := virtual.New(virtual.Config{})
			return d, cfg, err
		}
		a, err := f.CreateDrone(telloConfig(), "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.CreateDrone(telloConfig(), ""); !errors.Is(err, ErrCapacity) {
			t.Fatalf("2 機目の Tello の結果は %v でした", err)
		}
		if err := f.DeleteDrone(a.Id); err != nil {
			t.Fatal(err)
		}
		b, err := f.CreateDrone(telloConfig(), "")
		if err != nil || b.Id != "tello-2" {
			t.Fatalf("再作成の結果は %v, %v でした", b, err)
		}
	})
}

func TestGroundReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		a, d := createVirtual(t, f, "")
		if err := d.SetTelemetryEnabled(false); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		if get(t, f, a.Id).ConnectionState != lost {
			t.Fatal("接続の途絶が報告されませんでした")
		}
		time.Sleep(4095 * time.Millisecond)
		synctest.Wait()
		if get(t, f, a.Id).ConnectionState != lost {
			t.Fatal("再接続が早すぎました")
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if get(t, f, a.Id).ConnectionState != connected {
			t.Fatal("再接続されませんでした")
		}
	})
}
