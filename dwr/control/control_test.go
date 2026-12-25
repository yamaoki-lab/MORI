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
		d := &fakeDriver{
			takeoff:   func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
			sendRC:    func() error { <-releaseRC; return nil },
			emergency: func() error { return errSend },
		}
		c := newTestController(d)
		defer c.Stop()
		release := sync.OnceFunc(func() { close(releaseRC) })
		defer release()
		takeoff := make(chan error, 1)
		go func() { takeoff <- c.Takeoff(t.Context()) }()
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
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		d := &fakeDriver{sendRC: func() error { <-release; return nil }}
		c := newTestController(d)
		c.Takeoff(t.Context())
		time.Sleep(testTTL)
		checkCommands(t, d, "rc", 1)
		done := make(chan error, 1)
		go func() { done <- c.Stop() }()
		checkCommands(t, d, "stop", 1)
		select {
		case <-done:
			t.Error("送信中に Stop が戻りました")
		default:
		}
		close(release)
		synctest.Wait()
		c.Stop()
		checkCommands(t, d, "rc", 1)
	})
}
