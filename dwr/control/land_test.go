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
	"github.com/yamaoki-lab/MORI/dwr/tello"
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
		c.SendRC(driver.RC{Z: 1})
		start := time.Now()
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "land", 1)
		checkCommands(t, d, "rc", 2)
		c.SendRC(driver.RC{X: 1})
		const attemptsUntilGround = 12
		for i := 1; i < attemptsUntilGround; i++ {
			time.Sleep(testLand - time.Millisecond)
			checkCommands(t, d, "land", i)
			time.Sleep(time.Millisecond)
			checkCommands(t, d, "land", i+1)
			if got := d.commands("land")[i].at; !got.Equal(start.Add(time.Duration(i) * testLand)) {
				t.Errorf("着陸の送出時刻は %v でした", got)
			}
		}
		// ok が返っても, 着陸の確証が無ければ再送する.
		if c.LastLandAck() == 0 {
			t.Fatal("着陸への応答が記録されませんでした")
		}
		observeGround(t, c)
		if err := landResult(t, result); err != nil {
			t.Fatal(err)
		}
		rc := d.commands("rc")
		for _, sent := range rc[1:] {
			if sent.rc != (driver.RC{}) {
				t.Errorf("着陸中の RC = %+v", sent.rc)
			}
		}
		c.SendRC(driver.RC{Y: 1})
		time.Sleep(3 * testResend)
		checkCommands(t, d, "rc", len(rc))
		checkCommands(t, d, "land", attemptsUntilGround)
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
			go c.SendRC(driver.RC{Y: 1})
			waitSignal(t, ctx, rcSent)
			result := make(chan error, 1)
			go func() {
				if name == "land" {
					land, err := c.BeginLand(ctx)
					if err != nil {
						result <- err
						return
					}
					for len(d.commands("land")) == 0 && ctx.Err() == nil {
						time.Sleep(time.Millisecond)
					}
					observeGround(t, c)
					result <- <-land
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
					x := driver.RC{Z: 1}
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

// observeGround は, 地上で停止した機体の 2 つの状態を motorStopTime だけ空けて渡す.
func observeGround(t *testing.T, c *Controller) {
	t.Helper()
	at := monotime.Now()
	c.ObserveTelemetry(converted(t, "tof:10;time:12;", at))
	c.ObserveTelemetry(converted(t, "tof:10;time:12;", at+monotime.Time(motorStopTime)))
}

func TestLandedCheck(t *testing.T) {
	const s = monotime.Time(time.Second)
	type sample struct {
		state string
		at    monotime.Time
		want  bool
	}
	for _, tc := range []struct {
		name    string
		samples []sample
	}{
		// 以下の状態は, 2026-12-22 に Tello EDU 実機が着陸の前後で送ったものに倣っている.
		{"着地後, h が 0 に戻る前でも着陸と判断する", []sample{
			{"h:20;tof:33;time:26;", 0, false},
			{"h:0;tof:10;time:26;", s / 2, false},
			{"h:-10;tof:10;time:27;", s, false},
			{"h:40;tof:10;time:27;", 2 * s, false},
			{"h:50;tof:10;time:27;", 3 * s, true},
		}},
		{"離陸コマンドを送った直後の地上の状態では着陸と判断しない", []sample{
			{"h:0;tof:10;time:0;", 5 * s, false},
			{"h:0;tof:10;time:0;", 6300 * s / 1000, false},
			{"h:10;tof:33;time:1;", 6400 * s / 1000, false},
		}},
		{"同じモータ時間が 2 秒続くまで待つ", []sample{
			{"tof:10;time:5;", 0, false},
			{"tof:10;time:5;", 1999 * s / 1000, false},
			{"tof:10;time:5;", 2 * s, true},
		}},
		{"モータ時間が減ったら数え直す", []sample{
			{"tof:10;time:12;", 0, false},
			{"tof:10;time:0;", 3 * s, false},
			{"tof:10;time:0;", 4999 * s / 1000, false},
			{"tof:10;time:0;", 5 * s, true},
		}},
		{"地面までの距離が 10 cm を超える", []sample{
			{"tof:11;time:5;", 0, false},
			{"tof:11;time:5;", 2 * s, false},
		}},
		{"地面までの距離が正でない", []sample{
			{"tof:0;time:5;", 0, false},
			{"tof:0;time:5;", 2 * s, false},
			{"tof:-1;time:5;", 3 * s, false},
		}},
		{"モータの時間がない", []sample{
			{"tof:10;", 0, false},
			{"tof:10;", 2 * s, false},
		}},
		{"地面までの距離がない", []sample{
			{"time:5;", 0, false},
			{"time:5;", 2 * s, false},
		}},
		{"順序が入れ替わって届く", []sample{
			{"tof:10;time:5;", 2 * s, false},
			{"tof:10;time:5;", 0, false},
			{"tof:10;time:5;", 4 * s, true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			landed := NewLandedCheck()
			if landed(nil) {
				t.Error("nil を着陸と判断しました")
			}
			for _, x := range tc.samples {
				if got := landed(converted(t, x.state, x.at)); got != x.want {
					t.Errorf("%s を %v に受け取った時の判定は %v でした. 期待値は %v です", x.state, time.Duration(x.at), got, x.want)
				}
			}
		})
	}
}

func TestLandedCheckConcurrent(t *testing.T) {
	landed := NewLandedCheck()
	samples := []*dronev1alpha1.Telemetry{
		converted(t, "tof:10;time:0;", 0),
		converted(t, "tof:10;time:1;", 1),
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, sample := range samples {
		wg.Go(func() {
			<-start
			for range 64 {
				if landed(sample) {
					t.Error("2 秒を経過する前に着陸と判断しました")
				}
			}
		})
	}
	close(start)
	wg.Wait()
}

func TestLandedCheckAcrossFlights(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{land: noReply}
		c := newTestController(d)
		defer c.Stop()

		for i := 1; i <= 2; i++ {
			if err := c.Takeoff(t.Context()); err != nil {
				t.Fatal(err)
			}
			result := asyncLand(c, t.Context())
			synctest.Wait()
			c.ObserveTelemetry(converted(t, "tof:10;time:12;", monotime.Now()))
			synctest.Wait()
			select {
			case err := <-result:
				t.Fatalf("%d 回目の飛行で最初の状態を受け取っただけで着陸が終了しました. 結果は %v です", i, err)
			default:
			}
			time.Sleep(2 * time.Second)
			c.ObserveTelemetry(converted(t, "tof:10;time:12;", monotime.Now()))
			if err := landResult(t, result); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
		}
	})
}

func TestLandTelemetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{land: noReply}
		c := newTestController(d)
		defer c.Stop()
		c.Takeoff(t.Context())
		old := converted(t, "tof:10;time:0;", monotime.Now())
		c.ObserveTelemetry(old) // 離陸直後の地上の状態では RC を止めない.
		time.Sleep(testTTL)
		checkCommands(t, d, "rc", 1)
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "land", 1)
		c.ObserveTelemetry(old)
		c.ObserveTelemetry(converted(t, "tof:10;time:0;", monotime.Now()))
		c.ObserveTelemetry(converted(t, "tof:10;", monotime.Now()+monotime.Time(motorStopTime)))
		time.Sleep(testLand)
		checkCommands(t, d, "land", 2)
		observeGround(t, c)
		if err := landResult(t, result); err != nil {
			t.Fatal(err)
		}
		count := len(d.commands("rc"))
		c.SendRC(driver.RC{Y: 1})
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
		observeGround(t, c)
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
	for _, last := range []driver.RC{{}, {Z: 1}} {
		synctest.Test(t, func(t *testing.T) {
			d := &fakeDriver{land: noReply}
			c := newTestController(d)
			defer c.Stop()
			if err := c.Takeoff(t.Context()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := asyncLand(c, ctx)
			checkCommands(t, d, "land", 1)
			cancel()
			if err := landResult(t, result); err != context.Canceled {
				t.Fatal(err)
			}
			time.Sleep(time.Minute)
			if err := c.SendRC(last); err != nil {
				t.Fatal(err)
			}
			count := len(d.commands("rc"))
			observeGround(t, c)
			if last != (driver.RC{}) {
				count++
			}
			checkCommands(t, d, "rc", count)
			if got := d.commands("rc")[count-1].rc; got != (driver.RC{}) {
				t.Fatalf("着陸時に最後に送った RC は %+v でした", got)
			}
			if err := c.SendRC(driver.RC{Z: 1}); !errors.Is(err, ErrGrounded) {
				t.Fatalf("着陸後の SendRC の結果は %v でした. 期待値は ErrGrounded です", err)
			}
			c.SetRC(driver.RC{Z: 1}, time.Hour)
			time.Sleep(2 * testResend)
			checkCommands(t, d, "rc", count)
			checkCommands(t, d, "land", 1)
		})
	}
}

func TestLandNeutralFollowsInFlightRC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		d := &fakeDriver{land: noReply, sendRC: func() error { <-release; return nil }}
		c := newTestController(d)
		defer c.Stop()
		defer unblock()
		if err := c.Takeoff(t.Context()); err != nil {
			t.Fatal(err)
		}
		forward := driver.RC{Z: 1}
		c.SetRC(forward, time.Hour)
		checkCommands(t, d, "rc", 1)
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "land", 1)
		observeGround(t, c)
		if err := landResult(t, result); err != nil {
			t.Fatal(err)
		}
		checkCommands(t, d, "rc", 1)
		unblock()
		checkCommands(t, d, "rc", 2)
		if got := d.commands("rc"); got[0].rc != forward || got[1].rc != (driver.RC{}) {
			t.Fatalf("着陸前後に送った RC は %v でした", got)
		}
		time.Sleep(2 * testResend)
		checkCommands(t, d, "rc", 2)
	})
}

func TestLandNeutralAfterFailedZero(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sends int
		d := &fakeDriver{land: noReply, sendRC: func() error {
			sends++
			if sends == 2 {
				return errSend
			}
			return nil
		}}
		c := newTestController(d)
		defer c.Stop()
		if err := c.Takeoff(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := c.SendRC(driver.RC{Z: 1}); err != nil {
			t.Fatal(err)
		}
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "rc", 2)
		observeGround(t, c)
		if err := landResult(t, result); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * testResend)
		checkCommands(t, d, "rc", 3)
		if got := d.commands("rc")[2].rc; got != (driver.RC{}) {
			t.Fatalf("着陸確認に続く RC は %+v でした", got)
		}
	})
}

func TestStopDrainsLandingNeutralRC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		d := &fakeDriver{land: noReply, sendRC: func() error { <-release; return nil }}
		d.stop = func() error {
			if got := d.commands("rc"); len(got) != 2 || got[1].rc != (driver.RC{}) {
				t.Errorf("ドライバを止める前の RC は %v でした", got)
			}
			return nil
		}
		c := newTestController(d)
		defer c.Stop()
		defer unblock()
		if err := c.Takeoff(t.Context()); err != nil {
			t.Fatal(err)
		}
		c.SetRC(driver.RC{Z: 1}, time.Hour)
		checkCommands(t, d, "rc", 1)
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "land", 1)
		observeGround(t, c)
		if err := landResult(t, result); err != nil {
			t.Fatal(err)
		}
		stopped := make(chan error, 1)
		go func() { stopped <- c.Stop() }()
		// Stop が新規操作を禁止するまで待ってから, 送信中の RC を戻す.
		<-c.done
		unblock()
		if err := <-stopped; err != nil {
			t.Fatal(err)
		}
		checkCommands(t, d, "rc", 2)
	})
}

func TestTakeoffDiscardsCanceledLandEvidence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{land: noReply}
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
		if err := c.Takeoff(t.Context()); err != nil {
			t.Fatal(err)
		}
		observeGround(t, c)
		forward := driver.RC{Z: 1}
		if err := c.SendRC(forward); err != nil {
			t.Fatalf("離陸直後の地上状態で RC が拒否されました. 結果は %v です", err)
		}
		checkCommands(t, d, "rc", 1)
		if got := d.commands("rc")[0].rc; got != forward {
			t.Fatalf("離陸後に送った RC は %+v でした", got)
		}
	})
}

func TestEmergencyCancelsLandBeforeSending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempt context.Context
		d := &fakeDriver{
			land: func(ctx context.Context) error {
				attempt = ctx
				return noReply(ctx)
			},
			emergency: func() error {
				if !errors.Is(context.Cause(attempt), ErrEmergency) {
					t.Error("緊急停止を送る時に着陸を打ち切っていませんでした")
				}
				return nil
			},
		}
		c := newTestController(d)
		defer c.Stop()
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "land", 1)
		if err := c.Emergency(); err != nil {
			t.Fatal(err)
		}
		if err := landResult(t, result); !errors.Is(err, ErrEmergency) {
			t.Fatalf("緊急停止で打ち切った着陸の結果は %v でした", err)
		}
	})
}

func TestGroundedLandDoesNotSendRC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{land: noReply}
		c := newTestController(d)
		defer c.Stop()
		if err := c.SendRC(driver.RC{}); !errors.Is(err, ErrGrounded) {
			t.Fatalf("離陸前の SendRC の結果は %v でした", err)
		}
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "land", 1)
		c.ObserveTelemetry(nil)
		time.Sleep(testLand + testResend)
		checkCommands(t, d, "rc", 0)
		observeGround(t, c)
		if err := landResult(t, result); err != nil {
			t.Fatal(err)
		}
		checkCommands(t, d, "rc", 0)
	})
}

func TestLandAdmissionWhileBusyOrStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{land: noReply}
		c := newTestController(d)
		defer c.Stop()
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "land", 1)
		ctx, cancel := context.WithTimeout(t.Context(), testEmergency)
		defer cancel()
		if err := c.Takeoff(ctx); !errors.Is(err, ErrBusy) {
			t.Fatalf("着陸中の Takeoff の結果は %v でした", err)
		}
		if err := c.Land(ctx); !errors.Is(err, ErrBusy) {
			t.Fatalf("着陸中の 2 回目の Land の結果は %v でした", err)
		}
		if err := c.Emergency(); err != nil {
			t.Fatal(err)
		}
		if err := landResult(t, result); !errors.Is(err, ErrEmergency) {
			t.Fatal(err)
		}
		if err := c.Land(ctx); !errors.Is(err, ErrBusy) {
			t.Fatalf("緊急停止の再送中の Land の結果は %v でした", err)
		}
		checkCommands(t, d, "land", 1)
		if err := c.Stop(); err != nil {
			t.Fatal(err)
		}
		if err := c.Land(ctx); !errors.Is(err, ErrStopped) {
			t.Fatalf("Stop 後の Land の結果は %v でした", err)
		}
	})
}

func TestStopWaitsForLand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		d := &fakeDriver{land: func(ctx context.Context) error {
			<-ctx.Done()
			<-release
			return ctx.Err()
		}}
		c := newTestController(d)
		defer c.Stop()
		defer unblock()
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "land", 1)
		stopped := make(chan error, 1)
		go func() { stopped <- c.Stop() }()
		checkCommands(t, d, "stop", 1)
		select {
		case err := <-stopped:
			t.Fatalf("Land が戻る前に Stop が戻りました. 結果は %v です", err)
		default:
		}
		unblock()
		if err := landResult(t, result); !errors.Is(err, ErrStopped) {
			t.Fatalf("Stop で打ち切った着陸の結果は %v でした", err)
		}
		synctest.Wait()
		select {
		case err := <-stopped:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("Land が戻っても Stop が戻りませんでした")
		}
	})
}

func TestLandReturnsLastDriverError(t *testing.T) {
	for _, driverErr := range []error{
		errors.Join(driver.ErrNotSent, tello.ErrNotStarted),
		errors.Join(driver.ErrNotSent, context.DeadlineExceeded),
	} {
		t.Run(driverErr.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				attempts := 0
				d := &fakeDriver{land: func(ctx context.Context) error {
					attempts++
					switch attempts {
					case 1:
						return errSend
					case 2:
						return driverErr
					case 3:
						return noReply(ctx)
					default:
						return nil
					}
				}}
				c := newTestController(d)
				defer c.Stop()
				cause := errors.New("着陸要求を取り消しました")
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				result := asyncLand(c, ctx)
				time.Sleep(3 * testLand)
				checkCommands(t, d, "land", 4)
				cancel(cause)
				err := landResult(t, result)
				if !errors.Is(err, cause) || !errors.Is(err, driverErr) || errors.Is(err, errSend) {
					t.Fatalf("着陸を打ち切った時の結果は %v でした. 期待する原因は %v と %v です", err, cause, driverErr)
				}
				if !errors.Is(driverErr, context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("単なる応答待ちの期限切れが失敗に含まれました. 結果は %v です", err)
				}
			})
		})
	}
}

func TestLandingEvidenceAfterLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{land: noReply}
		c := newTestController(d)
		defer c.Stop()
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "land", 1)
		c.ObserveTelemetry(converted(t, "tof:10;time:5;", monotime.Now()))
		time.Sleep(time.Second)
		c.ResetLandingEvidence()
		time.Sleep(2 * time.Second)
		c.ObserveTelemetry(converted(t, "tof:10;time:5;", monotime.Now()))
		synctest.Wait()
		select {
		case <-result:
			t.Fatal("途絶の前の状態から着陸を判断しました")
		default:
		}
		time.Sleep(motorStopTime)
		c.ObserveTelemetry(converted(t, "tof:10;time:5;", monotime.Now()))
		if err := landResult(t, result); err != nil {
			t.Fatal(err)
		}
	})
}

// TestRetakeoffSendsPendingNeutralFirst は, 着陸を確認し, RC のループが 0 を送る前に再離陸しても,
// 新しい操作より先に前の飛行の RC を 0 に戻すことを確かめる.
// 呼び出し手順ではループとの順序を固定できないため, 着陸を確認して再離陸した後の状態を直接作る.
func TestRetakeoffSendsPendingNeutralFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{land: noReply}
		c := newTestController(d)
		defer c.Stop()
		c.rcMu.Lock()
		c.lastRC = driver.RC{Z: 1}
		c.rcMu.Unlock()
		c.mu.Lock()
		c.active, c.groundNeutral = true, true
		c.mu.Unlock()
		back := driver.RC{Z: -1}
		if err := c.SendRC(back); err != nil {
			t.Fatal(err)
		}
		checkCommands(t, d, "rc", 2)
		if got := d.commands("rc"); got[0].rc != (driver.RC{}) || got[1].rc != back {
			t.Fatalf("再離陸の後に送った RC は %v でした", got)
		}
	})
}

// TestGroundedLandAfterLinkClosedSendsNoRC は, 飛行を終えた後の地上で着陸を確認する際,
// 最後に送った RC が 0 でなくても RC を送らないことを確かめる.
func TestGroundedLandAfterLinkClosedSendsNoRC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{land: noReply}
		c := newTestController(d)
		defer c.Stop()
		if err := c.Takeoff(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := c.SendRC(driver.RC{Z: 1}); err != nil {
			t.Fatal(err)
		}
		c.LinkClosed()
		checkCommands(t, d, "rc", 1)
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "land", 1)
		observeGround(t, c)
		if err := landResult(t, result); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * testResend)
		checkCommands(t, d, "rc", 1)
	})
}

// TestEmergencyDropsPendingNeutral は, 着陸の確認で予約した 0 の RC が送信前に緊急停止で取り消されることを確かめる.
func TestEmergencyDropsPendingNeutral(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		d := &fakeDriver{land: noReply, sendRC: func() error { <-release; return nil }}
		c := newTestController(d)
		defer c.Stop()
		defer unblock()
		if err := c.Takeoff(t.Context()); err != nil {
			t.Fatal(err)
		}
		c.SetRC(driver.RC{Z: 1}, time.Hour)
		checkCommands(t, d, "rc", 1)
		result := asyncLand(c, t.Context())
		checkCommands(t, d, "land", 1)
		observeGround(t, c)
		if err := landResult(t, result); err != nil {
			t.Fatal(err)
		}
		if err := c.Emergency(); err != nil {
			t.Fatal(err)
		}
		unblock()
		time.Sleep(2 * testResend)
		checkCommands(t, d, "rc", 1)
	})
}
