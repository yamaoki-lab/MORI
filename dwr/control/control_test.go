package control

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
)

const (
	testTTL       = 20 * time.Millisecond
	testResend    = 40 * time.Millisecond
	testEmergency = 10 * time.Millisecond
	testLand      = 40 * time.Millisecond
)

var errSend = errors.New("送信エラー")

type transmission struct {
	command string
	rc      driver.RC
	at      time.Time
}

type fakeDriver struct {
	mu        sync.Mutex
	sent      []transmission
	takeoff   func(context.Context) error
	land      func(context.Context) error
	sendRC    func() error
	emergency func() error
	stop      func() error
}

func (d *fakeDriver) record(command string, rc driver.RC) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sent = append(d.sent, transmission{command, rc, time.Now()})
}

func (d *fakeDriver) commands(name string) []transmission {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []transmission
	for _, sent := range d.sent {
		if sent.command == name {
			out = append(out, sent)
		}
	}
	return out
}

func (*fakeDriver) Cameras() []driver.Camera                 { return nil }
func (*fakeDriver) Start(context.Context, driver.Sink) error { return nil }
func (d *fakeDriver) Stop() error {
	d.record("stop", driver.RC{})
	if d.stop != nil {
		return d.stop()
	}
	return nil
}
func (d *fakeDriver) Takeoff(ctx context.Context) error {
	d.record("takeoff", driver.RC{})
	if d.takeoff != nil {
		return d.takeoff(ctx)
	}
	return nil
}
func (d *fakeDriver) Land(ctx context.Context) error {
	d.record("land", driver.RC{})
	if d.land != nil {
		return d.land(ctx)
	}
	return nil
}
func (d *fakeDriver) Emergency() error {
	d.record("emergency", driver.RC{})
	if d.emergency != nil {
		return d.emergency()
	}
	return nil
}
func (d *fakeDriver) SendRC(rc driver.RC) error {
	d.record("rc", rc)
	if d.sendRC != nil {
		return d.sendRC()
	}
	return nil
}

func newTestController(d *fakeDriver) *Controller {
	return newController(d, nil, testTTL, testResend, testLand, testEmergency)
}

func checkCommands(t *testing.T, d *fakeDriver, name string, count int) {
	t.Helper()
	synctest.Wait()
	if got := d.commands(name); len(got) != count {
		t.Fatalf("%s: 命令数 = %d, want %d, %v", name, len(got), count, got)
	}
}

// TestRC は, 受信のたびに即送信し, 最後の操作と送信を起点に期限と再送までの時間を数え直すことを確かめる.
func TestRC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{takeoff: func(context.Context) error { return errSend }, sendRC: func() error { return errSend }}
		c := newTestController(d)
		defer c.Stop()
		x, y := driver.RC{Forward: 1}, driver.RC{Right: -1}
		c.SendRC(x)
		time.Sleep(2 * testResend)
		checkCommands(t, d, "rc", 0)
		if err := c.Takeoff(t.Context()); err != errSend {
			t.Fatal(err)
		}
		start := time.Now()
		if err := c.SendRC(x); err != errSend {
			t.Fatal(err)
		}
		checkCommands(t, d, "rc", 1)
		time.Sleep(testTTL / 2)
		c.SendRC(y)
		checkCommands(t, d, "rc", 2)
		time.Sleep(testTTL - time.Millisecond)
		checkCommands(t, d, "rc", 2)
		time.Sleep(time.Millisecond)
		checkCommands(t, d, "rc", 3)
		time.Sleep(testResend - time.Millisecond)
		checkCommands(t, d, "rc", 3)
		time.Sleep(time.Millisecond)
		checkCommands(t, d, "rc", 4)
		want := []transmission{
			{"rc", x, start},
			{"rc", y, start.Add(testTTL / 2)},
			{"rc", driver.RC{}, start.Add(3 * testTTL / 2)},
			{"rc", driver.RC{}, start.Add(3*testTTL/2 + testResend)},
		}
		if got := d.commands("rc"); !slices.Equal(got, want) {
			t.Errorf("RC = %v, want %v", got, want)
		}
		checkCommands(t, d, "takeoff", 1)
	})
}

func TestRCWithoutInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{}
		c := newTestController(d)
		defer c.Stop()
		synctest.Wait()
		c.Takeoff(t.Context())
		time.Sleep(testTTL - time.Millisecond)
		checkCommands(t, d, "rc", 0)
		time.Sleep(time.Millisecond)
		checkCommands(t, d, "rc", 1)
		if d.commands("rc")[0].rc != (driver.RC{}) {
			t.Fatal("初回の RC が 0 ではありません")
		}
	})
}

// TestEmergency は, 離陸の応答と RC の送信が終わるのを待たずに緊急停止が届くことを確かめる.
func TestEmergency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		releaseRC := make(chan struct{})
		d := &fakeDriver{sendRC: func() error { <-releaseRC; return nil }}
		c := newTestController(d)
		defer c.Stop()
		release := sync.OnceFunc(func() { close(releaseRC) })
		defer release()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var command context.Context
		d.takeoff = func(ctx context.Context) error {
			command = ctx
			<-ctx.Done()
			return ctx.Err()
		}
		d.emergency = func() error {
			if command.Err() == nil {
				t.Error("離陸の取り消し前に緊急停止を送りました")
			}
			return errSend
		}
		takeoff := make(chan error, 1)
		go func() { takeoff <- c.Takeoff(ctx) }()
		checkCommands(t, d, "takeoff", 1)
		go c.SendRC(driver.RC{Up: 1})
		checkCommands(t, d, "rc", 1)
		start := time.Now()
		result := make(chan error, 1)
		go func() { result <- c.Emergency() }()
		checkCommands(t, d, "emergency", 1)
		if err := <-result; err != errSend {
			t.Fatal(err)
		}
		if err := <-takeoff; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if err := c.Takeoff(t.Context()); err != ErrBusy {
			t.Fatal(err)
		}
		release()
		c.SendRC(driver.RC{Up: -1})
		checkCommands(t, d, "rc", 1)
		for i := 1; i < emergencyCount; i++ {
			time.Sleep(testEmergency - time.Millisecond)
			checkCommands(t, d, "emergency", i)
			time.Sleep(time.Millisecond)
			checkCommands(t, d, "emergency", i+1)
			if got := d.commands("emergency")[i].at; !got.Equal(start.Add(time.Duration(i) * testEmergency)) {
				t.Fatal(got)
			}
		}
		time.Sleep(2 * testResend)
		checkCommands(t, d, "rc", 1)
		checkCommands(t, d, "emergency", 4)
		d.takeoff = nil
		if err := c.Takeoff(t.Context()); err != nil {
			t.Fatalf("緊急停止の再送後の離陸の結果は %v でした", err)
		}
	})
}

func TestStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDriver{stop: func() error { return errSend }}
		c := newTestController(d)
		c.Takeoff(t.Context())
		c.SendRC(driver.RC{Up: 1})
		c.Emergency()
		start := time.Now()
		if err := c.Stop(); err != errSend {
			t.Fatal(err)
		}
		if err := c.Stop(); err != errSend {
			t.Fatal(err)
		}
		time.Sleep(4 * testResend)
		checkCommands(t, d, "rc", 1)
		checkCommands(t, d, "emergency", 4)
		checkCommands(t, d, "stop", 1)
		if got := d.commands("stop")[0].at; !got.Equal(start.Add(3 * testEmergency)) {
			t.Errorf("緊急停止の再送が終わる前に通信を停止しました: %v", got)
		}
		for _, err := range []error{c.Takeoff(t.Context()), c.SendRC(driver.RC{}), c.Emergency()} {
			if err != ErrStopped {
				t.Errorf("Stop 後のエラー = %v", err)
			}
		}
	})
}

// TestStopWaits は, 送信ループが戻る前に Stop が戻らないことを確かめる.
func TestStopWaits(t *testing.T) {
	rc, releaseRC := make(chan struct{}), make(chan struct{})
	takeoffCanceled, releaseTakeoff := make(chan struct{}), make(chan struct{})
	driverStopped := make(chan struct{})
	d := &fakeDriver{
		sendRC: func() error { close(rc); <-releaseRC; return nil },
		takeoff: func(ctx context.Context) error {
			<-ctx.Done()
			close(takeoffCanceled)
			<-releaseTakeoff
			return ctx.Err()
		},
		stop: func() error { close(driverStopped); return nil },
	}
	c := New(d, nil)
	takeoff, err := c.BeginTakeoff(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	go c.SendRC(driver.RC{Forward: 1})
	<-rc
	done := make(chan error, 1)
	go func() { done <- c.Stop() }()
	select {
	case <-driverStopped:
	case <-time.After(2 * time.Second):
		t.Error("RC が滞っている時にドライバを停止しませんでした")
	}
	select {
	case <-takeoffCanceled:
	default:
		t.Error("Stop が離陸の応答待ちを取り消していません")
	}
	select {
	case <-done:
		t.Fatal("送信中に Stop が戻りました")
	default:
	}
	close(releaseRC)
	select {
	case <-done:
		t.Fatal("離陸の応答待ちが終わる前に Stop が戻りました")
	case <-time.After(20 * time.Millisecond):
	}
	close(releaseTakeoff)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-takeoff; !errors.Is(err, context.Canceled) {
		t.Fatalf("離陸の結果は %v でした", err)
	}
	if len(d.commands("rc")) != 1 {
		t.Fatal("猶予が切れた後に 0 の RC を送りました")
	}
}

func TestTakeoffCancellationAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		d := &fakeDriver{takeoff: func(ctx context.Context) error {
			<-ctx.Done()
			return errors.Join(driver.ErrNotSent, ctx.Err())
		}}
		c := New(d, nil)
		defer c.Stop()
		expired, expire := context.WithCancel(t.Context())
		expire()
		if err := c.Takeoff(expired); !errors.Is(err, context.Canceled) {
			t.Fatalf("取り消し済みの命令の結果は %v でした", err)
		}
		checkCommands(t, d, "takeoff", 0)
		time.Sleep(512 * time.Millisecond)
		checkCommands(t, d, "rc", 0)
		takeoff := make(chan error, 1)
		go func() { takeoff <- c.Takeoff(ctx) }()
		checkCommands(t, d, "takeoff", 1)
		cancel()
		synctest.Wait()
		select {
		case err := <-takeoff:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("離陸の取り消し結果は %v でした", err)
			}
		default:
			t.Fatal("離陸が戻りませんでした")
		}
		time.Sleep(1024 * time.Millisecond)
		checkCommands(t, d, "rc", 0)
		d.takeoff = nil
		if err := c.Takeoff(t.Context()); err != nil {
			t.Fatalf("次の離陸の結果は %v でした", err)
		}
		if err := c.Takeoff(t.Context()); !errors.Is(err, ErrBusy) {
			t.Fatalf("飛行中の離陸の結果は %v でした", err)
		}
	})
}

// Mutex を待つ goroutine があるため, このテストでは実時間を使う.
func TestRCSerializationAndStop(t *testing.T) {
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	d := &fakeDriver{sendRC: func() error {
		entered <- struct{}{}
		<-release
		return nil
	}}
	c := New(d, nil)
	defer c.Stop()
	defer unblock()
	if err := c.Takeoff(t.Context()); err != nil {
		t.Fatal(err)
	}
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- c.SendRC(driver.RC{Forward: 1}) }()
	<-entered
	go func() { second <- c.SendRC(driver.RC{Up: 1}) }()
	select {
	case <-entered:
		t.Fatal("前の RC が戻る前に次の RC を送りました")
	case <-time.After(20 * time.Millisecond):
	}
	unblock()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	last := d.sent[len(d.sent)-2:]
	if last[0].command != "rc" || last[0].rc != (driver.RC{}) || last[1].command != "stop" {
		t.Fatalf("終了時の最後の命令は %v でした", last)
	}
}

func TestStopNeutralAfterInFlightRC(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 2)
	d := &fakeDriver{sendRC: func() error {
		entered <- struct{}{}
		<-release
		return nil
	}}
	c := New(d, nil)
	releaseRC := sync.OnceFunc(func() { close(release) })
	defer c.Stop()
	defer releaseRC()
	if err := c.Takeoff(t.Context()); err != nil {
		t.Fatal(err)
	}
	go c.SendRC(driver.RC{Forward: 1})
	<-entered
	done := make(chan error, 1)
	go func() { done <- c.Stop() }()
	select {
	case <-done:
		t.Fatal("前の RC が戻る前に Stop が戻りました")
	case <-entered:
		t.Fatal("前の RC が戻る前に 0 を送りました")
	case <-time.After(20 * time.Millisecond):
	}
	if len(d.commands("stop")) != 0 {
		t.Fatal("先行する RC と 0 の送信が終わる前にドライバを停止しました")
	}
	releaseRC()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	last := d.sent[len(d.sent)-2:]
	if last[0].command != "rc" || last[0].rc != (driver.RC{}) || last[1].command != "stop" {
		t.Fatalf("終了時の最後の命令は %v でした", last)
	}
}
