package control

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
	"github.com/yamaoki-lab/MORI/dwr/telemetry"
)

// TestLandRetry は, すぐにエラーが返る場合と応答が失われる場合の両方で, 間隔を空けて着陸を送り直すことを確かめる.
func TestLandRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		d := &fakeDriver{land: func(ctx context.Context) error {
			attempts++
			switch attempts {
			case 1:
				return errSend
			case 2:
				<-ctx.Done()
				return ctx.Err()
			default:
				return nil
			}
		}}
		c := newTestController(d)
		defer c.Stop()
		c.Takeoff(t.Context())
		c.SendRC(driver.RC{Forward: 1})
		start := time.Now()
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "land", 1)
		checkCommands(t, d, "rc", 2)
		c.SendRC(driver.RC{Right: 1})
		for i := 1; i < 3; i++ {
			time.Sleep(testLand - time.Millisecond)
			checkCommands(t, d, "land", i)
			time.Sleep(time.Millisecond)
			checkCommands(t, d, "land", i+1)
			if got := d.commands("land")[i].at; !got.Equal(start.Add(time.Duration(i) * testLand)) {
				t.Errorf("着陸の送出時刻 = %v", got)
			}
		}
		if err := landResult(t, result); err != nil {
			t.Fatal(err)
		}
		rc := d.commands("rc")
		for _, sent := range rc[1:] {
			if sent.rc != (driver.RC{}) {
				t.Errorf("着陸中の RC = %+v", sent.rc)
			}
		}
		c.SendRC(driver.RC{Up: 1})
		time.Sleep(3 * testResend)
		checkCommands(t, d, "rc", len(rc))
		checkCommands(t, d, "land", 3)
	})
}

func asyncLand(c *Controller, ctx context.Context) <-chan error {
	result := make(chan error, 1)
	go func() { result <- c.Land(ctx) }()
	return result
}

func landResult(t *testing.T, result <-chan error) error {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-result:
		return err
	default:
		t.Fatal("着陸処理が終了していません")
		return nil
	}
}

func noReply(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }

// TestSafetyInterrupt は, 離陸の応答待ちと送信中の RC のどちらも待たずに安全コマンドが送られることを確かめる.
func TestSafetyInterrupt(t *testing.T) {
	for _, name := range []string{"land", "emergency"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			takeoffSent, rcSent, releaseRC := make(chan struct{}), make(chan struct{}), make(chan struct{})
			rcStarted := sync.OnceFunc(func() { close(rcSent) })
			release := sync.OnceFunc(func() { close(releaseRC) })
			d := &fakeDriver{
				takeoff: func(ctx context.Context) error { close(takeoffSent); return noReply(ctx) },
				sendRC:  func() error { rcStarted(); <-releaseRC; return nil },
			}
			c := newController(d, nil, time.Hour, time.Hour, time.Hour, testEmergency)
			defer c.Stop()
			defer release()
			takeoff := make(chan error, 1)
			go func() { takeoff <- c.Takeoff(ctx) }()
			waitSignal(t, ctx, takeoffSent)
			go c.SendRC(driver.RC{Up: 1})
			waitSignal(t, ctx, rcSent)
			result := make(chan error, 1)
			go func() {
				if name == "land" {
					result <- c.Land(ctx)
				} else {
					result <- c.Emergency()
				}
			}()
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("安全コマンドが待たされました")
			}
			if len(d.commands(name)) == 0 {
				t.Fatal("安全コマンドが送られませんでした")
			}
			release()
			select {
			case err := <-takeoff:
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("離陸の応答待ちが終了しませんでした")
			}
		})
	}
}

func waitSignal(t *testing.T, ctx context.Context, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatal("命令が送られませんでした")
	}
}

func TestLandEnds(t *testing.T) {
	for _, kind := range []string{"cancel", "emergency", "stop"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := &fakeDriver{land: noReply}
				c := newTestController(d)
				defer c.Stop()
				c.Takeoff(t.Context())
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				result := asyncLand(c, ctx)
				checkCommands(t, d, "land", 1)
				var want error
				switch kind {
				case "cancel":
					cancel()
					want = context.Canceled
				case "emergency":
					start := time.Now()
					c.Emergency()
					checkCommands(t, d, "emergency", 1)
					if !d.commands("emergency")[0].at.Equal(start) {
						t.Fatal("緊急停止が遅れました")
					}
					want = ErrEmergency
				case "stop":
					stopped := make(chan error, 1)
					go func() { stopped <- c.Stop() }()
					synctest.Wait()
					select {
					case <-stopped:
					default:
						t.Error("Stop が着陸を打ち切りませんでした")
						cancel()
						<-stopped
					}
					want = ErrStopped
				}
				if err := landResult(t, result); !errors.Is(err, want) {
					t.Fatalf("Land = %v, want %v", err, want)
				}
				count := len(d.commands("rc"))
				time.Sleep(3 * testLand)
				checkCommands(t, d, "land", 1)
				if kind == "cancel" {
					if len(d.commands("rc")) <= count {
						t.Error("着陸をやめた後に 0 が再送されません")
					}
					x := driver.RC{Forward: 1}
					c.SendRC(x)
					sent := d.commands("rc")
					if sent[len(sent)-1].rc != x {
						t.Error("操作が再開されません")
					}
				} else {
					checkCommands(t, d, "rc", count)
				}
			})
		})
	}
}

func converted(t *testing.T, state string, at monotime.Time) *dronev1alpha1.Telemetry {
	t.Helper()
	tele, err := telemetry.Convert(telemetry.Raw(telemetry.FormatTello, at, []byte(state)))
	if err != nil {
		t.Fatal(err)
	}
	return tele
}

func TestDefaultLanded(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  bool
	}{
		{"h:0;tof:5;time:12;", true},
		{"h:0;tof:10;", true},
		{"h:0;tof:11;", false},
		{"h:10;tof:5;", false},
		{"h:0;", false},
		{"tof:5;", false},
		{"h:0;tof:0;", false},
		{"h:0;tof:-1;", false},
	} {
		if got := DefaultLanded(converted(t, tc.state, monotime.Now())); got != tc.want {
			t.Errorf("%s = %v, want %v", tc.state, got, tc.want)
		}
	}
	if DefaultLanded(nil) {
		t.Error("nil を地上と判断しました")
	}
}

func TestLandTelemetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{land: noReply}
		c := newTestController(d)
		defer c.Stop()
		c.Takeoff(t.Context())
		old := converted(t, "h:0;tof:5;", monotime.Now())
		c.ObserveTelemetry(old) // 離陸直後の地上の状態では RC を止めない.
		time.Sleep(testTTL)
		checkCommands(t, d, "rc", 1)
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "land", 1)
		c.ObserveTelemetry(old)
		c.ObserveTelemetry(converted(t, "h:8;tof:5;", monotime.Now()))
		c.ObserveTelemetry(converted(t, "h:0;", monotime.Now()))
		time.Sleep(testLand)
		checkCommands(t, d, "land", 2)
		c.ObserveTelemetry(converted(t, "h:0;tof:5;", monotime.Now()))
		if err := landResult(t, result); err != nil {
			t.Fatal(err)
		}
		count := len(d.commands("rc"))
		c.SendRC(driver.RC{Up: 1})
		time.Sleep(3 * testLand)
		checkCommands(t, d, "land", 2)
		checkCommands(t, d, "rc", count)
	})
}

func TestCustomLanded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{land: noReply}
		c := newController(d, func(t *dronev1alpha1.Telemetry) bool {
			return t.GetBatteryPercent() == 42 // 差し替えられた関数だけが判断することを確認するための値.
		}, testTTL, testResend, testLand, testEmergency)
		defer c.Stop()
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "land", 1)
		c.ObserveTelemetry(converted(t, "h:0;tof:5;", monotime.Now()))
		time.Sleep(testLand)
		checkCommands(t, d, "land", 2)
		c.ObserveTelemetry(converted(t, "bat:42;", monotime.Now()))
		if err := landResult(t, result); err != nil {
			t.Fatal(err)
		}
		time.Sleep(testLand)
		checkCommands(t, d, "land", 2)
	})
}

func TestLandCancelAfterError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{land: func(context.Context) error { return errSend }}
		c := newTestController(d)
		defer c.Stop()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := asyncLand(c, ctx)
		checkCommands(t, d, "land", 1)
		cancel()
		if err := landResult(t, result); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		time.Sleep(2 * testLand)
		checkCommands(t, d, "land", 1)
	})
}

// TestDefaultTiming は, 公開 API で指定どおりの間隔と回数が使われることを確かめる.
func TestDefaultTiming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{land: noReply}
		c := New(d, nil)
		defer c.Stop()
		c.Takeoff(t.Context())
		time.Sleep(511 * time.Millisecond)
		checkCommands(t, d, "rc", 0)
		time.Sleep(time.Millisecond)
		checkCommands(t, d, "rc", 1)
		time.Sleep(1023 * time.Millisecond)
		checkCommands(t, d, "rc", 1)
		time.Sleep(time.Millisecond)
		checkCommands(t, d, "rc", 2)
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "land", 1)
		time.Sleep(1023 * time.Millisecond)
		checkCommands(t, d, "land", 1)
		time.Sleep(time.Millisecond)
		checkCommands(t, d, "land", 2)
		c.Emergency()
		checkCommands(t, d, "emergency", 1)
		if err := landResult(t, result); err != ErrEmergency {
			t.Fatal(err)
		}
		for i := 1; i < 4; i++ {
			time.Sleep(255 * time.Millisecond)
			checkCommands(t, d, "emergency", i)
			time.Sleep(time.Millisecond)
			checkCommands(t, d, "emergency", i+1)
		}
		time.Sleep(1024 * time.Millisecond)
		checkCommands(t, d, "emergency", 4)
		checkCommands(t, d, "land", 2)
	})
}

// TestCanceledLandTelemetry は, 着陸の再送をやめた後に機体が着陸した場合にも RC を止めることを確かめる.
func TestCanceledLandTelemetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{land: noReply}
		c := newTestController(d)
		defer c.Stop()
		c.Takeoff(t.Context())
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := asyncLand(c, ctx)
		checkCommands(t, d, "land", 1)
		cancel()
		if err := landResult(t, result); err != context.Canceled {
			t.Fatal(err)
		}
		c.ObserveTelemetry(converted(t, "h:0;tof:5;", monotime.Now()))
		count := len(d.commands("rc"))
		c.SendRC(driver.RC{Forward: 1})
		time.Sleep(2 * testResend)
		checkCommands(t, d, "rc", count)
		checkCommands(t, d, "land", 1)
	})
}
