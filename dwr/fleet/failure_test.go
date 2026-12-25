package fleet

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/control"
	"github.com/yamaoki-lab/MORI/dwr/driver"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
	"github.com/yamaoki-lab/MORI/dwr/telemetry"
	"github.com/yamaoki-lab/MORI/dwr/virtual"
)

type commandDriver struct {
	*virtual.Driver
	takeoff   func(context.Context) error
	land      func(context.Context) error
	emergency func() error
}

func (d *commandDriver) Takeoff(ctx context.Context) error { return d.takeoff(ctx) }
func (d *commandDriver) Land(ctx context.Context) error    { return d.land(ctx) }
func (d *commandDriver) Emergency() error                  { return d.emergency() }

func createCommandDrone(t *testing.T, f *Fleet, setup func(*commandDriver)) string {
	t.Helper()
	f.build = func(cfg *pb.DroneConfig) (driver.Driver, *pb.DroneConfig, error) {
		v, normalized, err := buildDriver(cfg)
		if err != nil {
			return nil, nil, err
		}
		d := &commandDriver{Driver: v.(*virtual.Driver), takeoff: v.Takeoff, land: v.Land, emergency: v.Emergency}
		setup(d)
		return d, normalized, nil
	}
	a, err := f.CreateDrone(virtualConfig(), "")
	if err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	return a.Id
}

func requireFailure(t *testing.T, failure *pb.CommandFailure, command pb.Command, err error, since monotime.Time) {
	t.Helper()
	if failure == nil || failure.Command != command || failure.Message != err.Error() ||
		monotime.Time(failure.MonoNs) < since || monotime.Time(failure.MonoNs) > monotime.Now() {
		t.Fatalf("操作 %v の失敗記録は %v でした", command, failure)
	}
}

func TestTakeoffFailureDecisions(t *testing.T) {
	refused := errors.New("機体が離陸を拒否しました")
	for _, tt := range []struct {
		name string
		err  error
		lift bool
		want pb.FlightState
	}{
		{"未送信", errors.Join(driver.ErrNotSent, context.Canceled), false, grounded},
		{"離床後に応答なし", context.DeadlineExceeded, true, flying},
		{"離床なしで応答なし", context.DeadlineExceeded, false, landing},
		{"機体が拒否", refused, false, landing},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := New(Options{})
				defer f.Close()
				var landCalls atomic.Int32
				result := make(chan struct{})
				var attempt atomic.Int32
				id := createCommandDrone(t, f, func(d *commandDriver) {
					d.takeoff = func(ctx context.Context) error {
						n := attempt.Add(1)
						if n > 1 || tt.lift {
							if err := d.Driver.Takeoff(ctx); err != nil {
								return err
							}
						}
						if n > 1 {
							return nil
						}
						select {
						case <-result:
							return tt.err
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					d.land = func(context.Context) error {
						landCalls.Add(1)
						return nil
					}
				})
				lease := acquire(t, f, id, "pilot", lock)
				started := monotime.Now()
				if err := f.Takeoff(t.Context(), id, lease.LeaseId); err != nil {
					t.Fatal(err)
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if got := get(t, f, id).FlightState; got != takingOff {
					t.Fatalf("応答待ちの状態は %v でした", got)
				}
				close(result)
				synctest.Wait()
				state := get(t, f, id)
				if state.FlightState != tt.want {
					t.Fatalf("離陸失敗後の状態は %v でした", state.FlightState)
				}
				if got := landCalls.Load(); (got > 0) != (tt.want == landing) {
					t.Fatalf("着陸を %d 回送信しました", got)
				}
				requireFailure(t, state.LastCommandFailure, pb.Command_COMMAND_TAKEOFF, tt.err, started)
				if tt.want == landing {
					time.Sleep(3 * time.Second)
					synctest.Wait()
					if got := get(t, f, id).FlightState; got != grounded {
						t.Fatalf("自動着陸後の状態は %v でした", got)
					}
					lease = acquire(t, f, id, "pilot", lock)
				}
				if tt.want == grounded || tt.want == landing {
					if err := f.Takeoff(t.Context(), id, lease.LeaseId); err != nil {
						t.Fatal(err)
					}
					time.Sleep(2 * time.Second)
					synctest.Wait()
					if got := get(t, f, id).FlightState; got != flying {
						t.Fatalf("再度の離陸後の状態は %v でした", got)
					}
				}
				requireFailure(t, get(t, f, id).LastCommandFailure, pb.Command_COMMAND_TAKEOFF, tt.err, started)
			})
		})
	}
}

func TestLandedCheckAcrossFlights(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		id := createCommandDrone(t, f, func(d *commandDriver) {
			// 離着陸の直後に同じモータ時間を報告する場合を, 状態の変化だけを入力して再現する.
			d.takeoff = func(context.Context) error { return nil }
			d.land = func(context.Context) error { return nil }
		})
		e := f.entries[id]
		observe := func(payload string) {
			e.Telemetry(telemetry.Raw(telemetry.FormatTello, monotime.Now(), []byte(payload)))
			synctest.Wait()
		}

		for i := 1; i <= 2; i++ {
			lease := acquire(t, f, id, "pilot", lock)
			if err := f.Takeoff(t.Context(), id, lease.LeaseId); err != nil {
				t.Fatal(err)
			}
			if i == 1 {
				observe("tof:33;time:0;")
				if got := get(t, f, id).FlightState; got != flying {
					t.Fatalf("1 回目の離陸後の状態は %v でした", got)
				}
			}
			if err := f.Land(id); err != nil {
				t.Fatal(err)
			}
			observe("tof:10;time:0;")
			if got := get(t, f, id).FlightState; got != landing {
				t.Fatalf("%d 回目の飛行で最初の状態を受け取った後は %v でした", i, got)
			}
			time.Sleep(2 * time.Second)
			observe("tof:10;time:0;")
			if got := get(t, f, id).FlightState; got != grounded {
				t.Fatalf("%d 回目の着陸後の状態は %v でした", i, got)
			}
			time.Sleep(time.Second)
		}
	})
}

func TestSafetyCommandFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		landError := errors.New("着陸の送信に失敗しました")
		firstError := errors.New("最初の緊急停止に失敗しました")
		retryError := errors.New("緊急停止の再送に失敗しました")
		var emergencyCalls atomic.Int32
		id := createCommandDrone(t, f, func(d *commandDriver) {
			d.land = func(context.Context) error { return landError }
			d.emergency = func() error {
				switch emergencyCalls.Add(1) {
				case 1:
					return firstError
				case 2:
					return retryError
				default:
					return d.Driver.Emergency()
				}
			}
		})
		launch(t, f, id, lock)
		watch, stopWatch := f.WatchDrones()
		defer stopWatch()
		<-watch
		started := monotime.Now()
		if err := f.Land(id); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		requireFailure(t, get(t, f, id).LastCommandFailure, pb.Command_COMMAND_LAND, landError, started)
		var advertised *pb.CommandFailure
		for len(watch) > 0 {
			advertised = (<-watch).GetDrone().GetLastCommandFailure()
		}
		requireFailure(t, advertised, pb.Command_COMMAND_LAND, landError, started)
		if err := f.Emergency(id); !errors.Is(err, firstError) {
			t.Fatalf("緊急停止の結果は %v でした", err)
		}
		requireFailure(t, get(t, f, id).LastCommandFailure, pb.Command_COMMAND_EMERGENCY, firstError, started)
		if err := f.Land(id); !errors.Is(err, control.ErrBusy) {
			t.Fatalf("緊急停止の再送中に fleet へ着陸を要求した結果は %v でした", err)
		}
		time.Sleep(256 * time.Millisecond)
		synctest.Wait()
		requireFailure(t, get(t, f, id).LastCommandFailure, pb.Command_COMMAND_EMERGENCY, retryError, started)
		time.Sleep(time.Second)
		synctest.Wait()
		requireFailure(t, get(t, f, id).LastCommandFailure, pb.Command_COMMAND_EMERGENCY, retryError, started)
	})
}

func TestLandWithoutReplyIsNotFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		landError := errors.New("機体が着陸を断りました")
		var calls atomic.Int32
		var afterWaits monotime.Time
		id := createCommandDrone(t, f, func(d *commandDriver) {
			d.land = func(ctx context.Context) error {
				// 機体は着陸し終えるまで応答しないので, 最初の 2 回は応答の期限が切れる.
				if calls.Add(1) <= 2 {
					<-ctx.Done()
					afterWaits = monotime.Now()
					return fmt.Errorf("着陸の応答がありません: %w", ctx.Err())
				}
				return landError
			}
		})
		launch(t, f, id, lock)
		if err := f.Land(id); err != nil {
			t.Fatal(err)
		}
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		if failure := get(t, f, id).LastCommandFailure; failure != nil {
			t.Fatalf("応答を待っているだけなのに, 失敗が %v と記録されました", failure)
		}
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		requireFailure(t, get(t, f, id).LastCommandFailure, pb.Command_COMMAND_LAND, landError, afterWaits)
	})
}
