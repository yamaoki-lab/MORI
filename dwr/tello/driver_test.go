package tello

import (
	"context"
	"errors"
	"math"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/tello/tellotest"
)

// startDriver は, s につながった Driver を返す.
func startDriver(t *testing.T, s *tellotest.Server) *Driver {
	t.Helper()
	d := New(Config{Addr: s.Addr()})
	d.connectInterval = 10 * time.Millisecond
	t.Cleanup(func() { d.Stop() })
	if err := d.Start(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	return d
}

// async は, f を別の goroutine で呼び, 結果を受け取る関数を返す. 5 秒で終わらなければテストを失敗させる.
func async(t *testing.T, f func() error) (wait func() error) {
	t.Helper()
	ch := make(chan error, 1)
	go func() { ch <- f() }()
	return func() error {
		t.Helper()
		select {
		case err := <-ch:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("5 秒待っても戻りませんでした")
			return nil
		}
	}
}

func TestStartAndSendRC(t *testing.T) {
	s := tellotest.NewServer(t)
	d := startDriver(t, s)
	if err := d.Start(t.Context(), nil); err == nil {
		t.Error("second Start succeeded")
	}
	if err := d.SendRC(driver.RC{Right: 0.1, Forward: -0.2, Up: 0.3, Yaw: -0.4}); err != nil {
		t.Fatal(err)
	}
	s.Wait(t, "rc 10 -20 30 -40", 1)
	if got, want := s.Received(), []string{"command", "rc 10 -20 30 -40"}; !slices.Equal(got, want) {
		t.Errorf("received %q, want %q", got, want)
	}
}

func TestRCCommand(t *testing.T) {
	for _, tt := range []struct {
		rc   driver.RC
		want string
	}{
		{driver.RC{}, "rc 0 0 0 0"},
		{driver.RC{Right: 1, Forward: -1, Up: 2, Yaw: -2}, "rc 100 -100 100 -100"},
		{driver.RC{Right: 0.29, Forward: -0.29, Up: 0.006, Yaw: math.NaN()}, "rc 29 -29 1 0"},
	} {
		if got := rcCommand(tt.rc); got != tt.want {
			t.Errorf("rcCommand(%+v) = %q, want %q", tt.rc, got, tt.want)
		}
	}
}

// TestStartRetries は, "command" またはその応答が失われても, 間隔を空けて送り直し, つながることを確かめる.
func TestStartRetries(t *testing.T) {
	s := tellotest.NewServer(t)
	s.Script("command", "", "error", "ok")
	begin := time.Now()
	startDriver(t, s)
	if got := time.Since(begin); got < 20*time.Millisecond {
		t.Errorf("connected after %v, want two intervals of 10ms", got)
	}
	if got, want := s.Received(), []string{"command", "command", "command"}; !slices.Equal(got, want) {
		t.Errorf("received %q, want %q", got, want)
	}
}

// TestStartGivesUp は, ctx が終わると, つながらなかった理由を返して元の状態に戻ることを確かめる.
func TestStartGivesUp(t *testing.T) {
	for reply, isWant := range map[string]func(error) bool{
		"": func(err error) bool { return errors.Is(err, context.DeadlineExceeded) },
		"error Not joystick\r\n": func(err error) bool {
			var re *ReplyError
			return errors.As(err, &re) && *re == ReplyError{Command: "command", Reply: "error Not joystick"}
		},
	} {
		s := tellotest.NewServer(t)
		s.Script("command", reply)
		d := New(Config{Addr: s.Addr()})
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		if err := d.Start(ctx, nil); !isWant(err) {
			t.Errorf("reply %q: Start = %v", reply, err)
		}
		if err := d.SendRC(driver.RC{}); !errors.Is(err, ErrNotStarted) {
			t.Errorf("SendRC after a failed Start = %v, want ErrNotStarted", err)
		}
		if err := d.Stop(); err != nil {
			t.Errorf("Stop after a failed Start = %v", err)
		}
	}
}

// TestStopWhileStarting は, つながるのを待っている Start を Stop で終わらせられることを確かめる.
func TestStopWhileStarting(t *testing.T) {
	s := tellotest.NewServer(t)
	s.Script("command", "")
	d := New(Config{Addr: s.Addr()})
	d.connectInterval = 50 * time.Millisecond
	start := async(t, func() error { return d.Start(context.Background(), nil) })
	s.Wait(t, "command", 1)
	if err := d.Stop(); err != nil {
		t.Errorf("Stop = %v", err)
	}
	if err := start(); !errors.Is(err, ErrNotStarted) {
		t.Errorf("Start = %v, want ErrNotStarted", err)
	}
}

// TestForeignSender は, 機体ではない相手からの応答を無視することを確かめる.
func TestForeignSender(t *testing.T) {
	s := tellotest.NewServer(t)
	s.Script("command", "")
	d := New(Config{Addr: s.Addr()})
	d.connectInterval = time.Minute
	defer d.Stop()
	start := async(t, func() error { return d.Start(t.Context(), nil) })
	s.Wait(t, "command", 1)

	port := d.current().conn.LocalAddr().(*net.UDPAddr).Port
	other, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Write([]byte("error")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond) // 無視されなければ, この間に届く.
	s.Send("ok")
	if err := start(); err != nil {
		t.Errorf("Start = %v", err)
	}
}

// TestStop は, Stop が固定したポートを解放し, 同じポートで何度でもつなぎ直せることを確かめる.
func TestStop(t *testing.T) {
	s := tellotest.NewServer(t)
	free, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	local := free.LocalAddr().String()
	free.Close()

	d := New(Config{Addr: s.Addr(), LocalAddr: local})
	for range 3 {
		if err := d.Start(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if got := d.current().conn.LocalAddr().String(); got != local {
			t.Errorf("local address = %s, want %s", got, local)
		}
		l := d.current()
		if err := async(t, d.Stop)(); err != nil {
			t.Errorf("Stop = %v", err)
		}
		select {
		case <-l.done:
		default:
			t.Error("Stop returned before the receiver ended")
		}
		if err := l.send("command"); !errors.Is(err, ErrNotStarted) {
			t.Errorf("send after Stop = %v, want ErrNotStarted", err)
		}
		if err := d.Stop(); err != nil {
			t.Errorf("second Stop = %v", err)
		}
	}
	if err := d.SendRC(driver.RC{}); !errors.Is(err, ErrNotStarted) {
		t.Errorf("SendRC after Stop = %v, want ErrNotStarted", err)
	}
}

func TestBadAddress(t *testing.T) {
	for _, cfg := range []Config{{Addr: "no port"}, {LocalAddr: "no port"}} {
		if err := New(cfg).Start(t.Context(), nil); err == nil {
			t.Errorf("Start with %+v succeeded", cfg)
		}
	}
	if got := New(Config{}).cfg.Addr; got != DefaultAddr {
		t.Errorf("default address = %q", got)
	}
}
