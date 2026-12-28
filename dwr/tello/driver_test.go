package tello

import (
	"context"
	"errors"
	"math"
	"net"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/tello/tellotest"
)

// testConfig は, s につながり, 空いているポートで受信する設定を返す.
func testConfig(s *tellotest.Server) Config {
	return Config{Addr: s.Addr(), StateAddr: "127.0.0.1:0", VideoAddr: "127.0.0.1:0"}
}

// startDriver は, s につながった Driver を返す.
func startDriver(t *testing.T, s *tellotest.Server) *Driver {
	t.Helper()
	d := New(testConfig(s))
	d.connectInterval = 10 * time.Millisecond
	t.Cleanup(func() { d.Stop() })
	if err := d.Start(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-d.current().videoDone:
	case <-time.After(5 * time.Second):
		t.Fatal("映像の開始を確認できませんでした")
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

func TestFlight(t *testing.T) {
	s := tellotest.NewServer(t)
	d := startDriver(t, s)
	if err := d.Start(t.Context(), nil); err == nil {
		t.Error("second Start succeeded")
	}
	if err := d.Takeoff(t.Context()); err != nil || !s.Flying() {
		t.Fatalf("Takeoff = %v, flying = %v", err, s.Flying())
	}
	if err := d.SendRC(driver.RC{X: -0.1, Y: 0.3, Z: -0.2, Yaw: 0.4}); err != nil {
		t.Fatal(err)
	}
	s.Wait(t, "rc 10 -20 30 -40", 1)
	if err := d.Land(t.Context()); err != nil || s.Flying() {
		t.Fatalf("Land = %v, flying = %v", err, s.Flying())
	}
	want := []string{"command", "streamon", "takeoff", "rc 10 -20 30 -40", "land"}
	if got := s.Received(); !slices.Equal(got, want) {
		t.Errorf("received %q, want %q", got, want)
	}
}

func TestRCCommand(t *testing.T) {
	for _, tt := range []struct {
		rc   driver.RC
		want string
	}{
		{driver.RC{}, "rc 0 0 0 0"},
		{driver.RC{X: 0.25}, "rc -25 0 0 0"},
		{driver.RC{X: -0.25}, "rc 25 0 0 0"},
		{driver.RC{Y: 0.50}, "rc 0 0 50 0"},
		{driver.RC{Y: -0.50}, "rc 0 0 -50 0"},
		{driver.RC{Z: 0.75}, "rc 0 75 0 0"},
		{driver.RC{Z: -0.75}, "rc 0 -75 0 0"},
		{driver.RC{Yaw: 1}, "rc 0 0 0 -100"},
		{driver.RC{Yaw: -1}, "rc 0 0 0 100"},
		{driver.RC{X: -2, Y: 2, Z: -2, Yaw: 2}, "rc 100 -100 100 -100"},
		{driver.RC{X: -0.29, Y: 0.006, Z: -0.29, Yaw: math.NaN()}, "rc 29 -29 1 0"},
	} {
		if got := rcCommand(tt.rc); got != tt.want {
			t.Errorf("RC %+v のコマンドは %q でした. 期待値は %q です", tt.rc, got, tt.want)
		}
	}
}

// TestStartRetries は, "command" と "streamon", またはその応答が失われても, 間隔を空けて送り直し, つながることを確かめる.
func TestStartRetries(t *testing.T) {
	s := tellotest.NewServer(t)
	s.Script("command", "", "error", "ok")
	s.Script("streamon", "", "error", "ok")
	begin := time.Now()
	d := New(testConfig(s))
	d.connectInterval = 10 * time.Millisecond
	defer d.Stop()
	got := &videoSink{newSink(), make(chan bool, 4)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := d.Start(ctx, got); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-d.current().videoDone:
	case <-time.After(5 * time.Second):
		t.Fatal("映像が開始しませんでした")
	}
	if len(got.ready) != 2 || <-got.ready || !<-got.ready {
		t.Fatal("映像の開始待ちと開始の通知が揃いませんでした")
	}
	if got := time.Since(begin); got < 40*time.Millisecond {
		t.Errorf("connected after %v, want four intervals of 10ms", got)
	}
	if got, want := s.Received(), []string{"command", "command", "command", "streamon", "streamon", "streamon"}; !slices.Equal(got, want) {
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
		d := New(testConfig(s))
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
	s.Script("command", "error")
	d := New(testConfig(s))
	d.connectInterval = time.Minute
	start := async(t, func() error { return d.Start(context.Background(), nil) })
	s.Wait(t, "command", 1)
	// 応答待ちの後の再送間隔にも Stop が割り込めることを確認する.
	for deadline := time.Now().Add(5 * time.Second); ; {
		if time.Now().After(deadline) {
			t.Fatal("応答待ちが終了しませんでした")
		}
		l := d.current()
		l.mu.Lock()
		pending := l.pending != nil
		l.mu.Unlock()
		if !pending {
			break
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	for _, err := range []error{d.SendRC(driver.RC{}), d.Takeoff(ctx), d.Land(ctx)} {
		if !errors.Is(err, ErrNotStarted) {
			t.Fatalf("接続中の命令の結果は %v でした", err)
		}
	}
	if err := d.Stop(); err != nil {
		t.Errorf("Stop = %v", err)
	}
	if err := start(); !errors.Is(err, ErrNotStarted) {
		t.Errorf("Start = %v, want ErrNotStarted", err)
	}
}

func TestReplyError(t *testing.T) {
	s := tellotest.NewServer(t)
	d := startDriver(t, s)
	s.Script("takeoff", "error Motor stop\r\n")
	err := d.Takeoff(t.Context())
	var re *ReplyError
	if !errors.As(err, &re) || re.Command != "takeoff" || re.Reply != "error Motor stop" {
		t.Errorf("Takeoff = %v, want a ReplyError", err)
	}
	// 失敗した命令は, 次の命令を妨げない.
	if err := d.Takeoff(t.Context()); err != nil {
		t.Errorf("second Takeoff = %v", err)
	}
}

// TestBusy は, 応答を待っている間に来た離陸が, 後で実行されずに断られることを確かめる.
func TestBusy(t *testing.T) {
	s := tellotest.NewServer(t)
	d := startDriver(t, s)
	s.Script("takeoff", "")
	first := async(t, func() error { return d.Takeoff(t.Context()) })
	s.Wait(t, "takeoff", 1)
	if err := d.Takeoff(t.Context()); !errors.Is(err, ErrBusy) {
		t.Errorf("second Takeoff = %v, want ErrBusy", err)
	}
	s.Send("ok")
	if err := first(); err != nil {
		t.Errorf("first Takeoff = %v", err)
	}
	if got, want := s.Received(), []string{"command", "streamon", "takeoff"}; !slices.Equal(got, want) {
		t.Errorf("received %q, want %q", got, want)
	}
}

// TestInterrupt は, 応答待ちの離陸の完了を待たずに, 着陸と緊急停止が送られることを確かめる.
func TestInterrupt(t *testing.T) {
	for _, tt := range []struct {
		cmd  string
		call func(*Driver) error
	}{
		{"land", func(d *Driver) error { return d.Land(context.Background()) }},
		{"emergency", (*Driver).Emergency},
	} {
		t.Run(tt.cmd, func(t *testing.T) {
			s := tellotest.NewServer(t)
			d := startDriver(t, s)
			s.Script("takeoff", "")
			s.Script("land", "ok")
			takeoff := async(t, func() error { return d.Takeoff(t.Context()) })
			s.Wait(t, "takeoff", 1)
			if err := async(t, func() error { return tt.call(d) })(); err != nil {
				t.Errorf("%s = %v", tt.cmd, err)
			}
			s.Wait(t, tt.cmd, 1)
			if err := takeoff(); !errors.Is(err, ErrSuperseded) {
				t.Errorf("Takeoff = %v, want ErrSuperseded", err)
			}
			if err := d.Takeoff(t.Context()); err != nil {
				t.Errorf("Takeoff after %s = %v", tt.cmd, err)
			}
		})
	}
}

// TestLateReply は, 待つのをやめた命令の応答が遅れて届いても, 次の命令の応答として扱われないことを確かめる.
func TestLateReply(t *testing.T) {
	s := tellotest.NewServer(t)
	d := startDriver(t, s)
	s.Script("takeoff", "", "error")
	ctx, cancel := context.WithCancel(t.Context())
	takeoff := async(t, func() error { return d.Takeoff(ctx) })
	s.Wait(t, "takeoff", 1)
	cancel()
	if err := takeoff(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Takeoff = %v, want Canceled", err)
	}
	s.Send("ok")
	time.Sleep(20 * time.Millisecond) // 遅れた応答が届くのを待つ.
	var re *ReplyError
	if err := d.Takeoff(t.Context()); !errors.As(err, &re) {
		t.Errorf("second Takeoff = %v, want its own ReplyError", err)
	}
}

// TestExtraReplies は, 1 つの命令に応答が続けて届いても, 受信が止まらないことを確かめる.
func TestExtraReplies(t *testing.T) {
	s := tellotest.NewServer(t)
	d := startDriver(t, s)
	l := d.current()
	l.mu.Lock()
	l.pending = &call{reply: make(chan string, 1), superseded: make(chan struct{})}
	l.mu.Unlock()
	s.Send("ok")
	s.Send("ok")
	time.Sleep(20 * time.Millisecond) // 2 つとも届くのを待つ.
	if err := async(t, d.Emergency)(); err != nil {
		t.Errorf("Emergency = %v", err)
	}
}

// TestForeignSender は, 機体ではない相手からの応答を無視することを確かめる.
func TestForeignSender(t *testing.T) {
	s := tellotest.NewServer(t)
	s.Script("command", "")
	s.Script("streamon", "ok")
	d := New(testConfig(s))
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

// TestStop は, Stop が応答待ちの命令を終わらせ, 固定したポートを解放することを確かめる.
func TestStop(t *testing.T) {
	s := tellotest.NewServer(t)
	free, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	local := free.LocalAddr().String()
	free.Close()

	cfg := testConfig(s)
	cfg.LocalAddr = local
	d := New(cfg)
	for i := range 3 {
		if err := d.Start(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if got := d.current().conn.LocalAddr().String(); got != local {
			t.Errorf("local address = %s, want %s", got, local)
		}
		<-d.current().videoDone
		l := d.current()
		s.Script("land", "")
		land := async(t, func() error { return d.Land(context.Background()) })
		s.Wait(t, "land", i+1)
		if err := async(t, d.Stop)(); err != nil {
			t.Errorf("Stop = %v", err)
		}
		select {
		case <-l.done:
		default:
			t.Error("Stop returned before the receiver ended")
		}
		if err := l.send("land"); !errors.Is(err, ErrNotStarted) {
			t.Errorf("send after Stop = %v, want ErrNotStarted", err)
		}
		if err := land(); !errors.Is(err, ErrNotStarted) {
			t.Errorf("Land = %v, want ErrNotStarted", err)
		}
		if err := d.Stop(); err != nil {
			t.Errorf("second Stop = %v", err)
		}
	}
	for name, err := range map[string]error{"Emergency": d.Emergency(), "SendRC": d.SendRC(driver.RC{}), "Land": d.Land(t.Context())} {
		if !errors.Is(err, ErrNotStarted) {
			t.Errorf("%s after Stop = %v, want ErrNotStarted", name, err)
		}
	}
}

func TestBadAddress(t *testing.T) {
	for _, cfg := range []Config{{Addr: "no port"}, {LocalAddr: "no port"}, {StateAddr: "no port"}, {VideoAddr: "no port"}} {
		if err := New(cfg).Start(t.Context(), nil); err == nil {
			t.Errorf("Start with %+v succeeded", cfg)
		}
	}
	want := Config{Addr: DefaultAddr, StateAddr: DefaultStateAddr, VideoAddr: DefaultVideoAddr, VideoPacketSize: DefaultVideoPacketSize}
	if got := New(Config{}).cfg; got != want {
		t.Errorf("default config = %+v, want %+v", got, want)
	}
}

// TestCanceledCommand は, 送信前に打ち切られた命令が機体に届かないことを確かめる.
func TestCanceledCommand(t *testing.T) {
	s := tellotest.NewServer(t)
	d := startDriver(t, s)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, call := range []func(context.Context) error{d.Takeoff, d.Land} {
		if err := call(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("命令の結果 = %v", err)
		}
	}
	// 後続の命令への応答を待ち, 先行する命令が届いていないことを確認する.
	if err := d.Takeoff(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := s.Received(), []string{"command", "streamon", "takeoff"}; !slices.Equal(got, want) {
		t.Errorf("received %q, want %q", got, want)
	}
}

// videoSink は, 映像の開始状況も受け取る.
type videoSink struct {
	*sink
	ready chan bool
}

func (s *videoSink) VideoReady(camera string, ready bool) { s.ready <- ready }

func TestVideoPending(t *testing.T) {
	s := tellotest.NewServer(t)
	s.Script("streamon", "")
	s.Script("emergency", "")
	d := New(testConfig(s))
	d.connectInterval = time.Minute
	defer d.Stop()
	got := &videoSink{newSink(), make(chan bool, 4)}
	ctx, cancel := context.WithCancel(t.Context())
	if err := d.Start(ctx, got); err != nil {
		t.Fatal(err)
	}
	cancel() // 映像の再送は Start の ctx に依存しない.
	select {
	case ready := <-got.ready:
		if ready {
			t.Fatal("応答前に映像の開始が通知されました")
		}
	case <-time.After(time.Second):
		t.Fatal("映像の開始待ちが通知されませんでした")
	}
	s.Wait(t, "streamon", 1)
	if err := d.Takeoff(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := d.SendRC(driver.RC{Z: 0.5}); err != nil {
		t.Fatal(err)
	}
	if err := d.Land(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := d.Emergency(); err != nil {
		t.Fatal(err)
	}
	s.Wait(t, "emergency", 1)
	select {
	case ready := <-got.ready:
		t.Fatalf("応答を受けていないのに映像の状態が %v になりました", ready)
	default:
	}
}

func TestFailedStartLinkLost(t *testing.T) {
	s, got := tellotest.NewServer(t), newSink()
	s.Script("command", "")
	d := New(testConfig(s))
	defer d.Stop()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	start := async(t, func() error { return d.Start(ctx, got) })
	s.Wait(t, "command", 1)
	s.SendState(t, stateAddr(d), "h:0;")
	got.wantLink(t, driver.LinkUp)
	got.wantState(t, "h:0;")
	cancel()
	if err := start(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start の結果は %v でした", err)
	}
	got.wantLink(t, driver.LinkLost)
	got.wantNothing(t)
}

func TestNoRoute(t *testing.T) {
	for _, tt := range []struct {
		cause error
		route bool
	}{
		{syscall.ENETUNREACH, true},
		{syscall.EHOSTUNREACH, true},
		{syscall.Errno(10051), true},
		{syscall.Errno(10065), true},
		{syscall.EACCES, false},
		{context.DeadlineExceeded, false},
	} {
		err := sendError("command", &net.OpError{Op: "write", Net: "udp", Err: tt.cause})
		if errors.Is(err, ErrNoRoute) != tt.route || errors.Is(err, driver.ErrNotSent) != tt.route || !errors.Is(err, tt.cause) {
			t.Errorf("%v の分類結果は %v でした", tt.cause, err)
		}
	}
}

func TestCancelBeforeSendUnderLinkLock(t *testing.T) {
	s := tellotest.NewServer(t)
	d := startDriver(t, s)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	l := d.current()
	l.mu.Lock()
	started := make(chan struct{})
	wait := async(t, func() error {
		close(started)
		return d.Takeoff(ctx)
	})
	<-started
	time.Sleep(15 * time.Millisecond)
	cancel()
	l.mu.Unlock()
	if err := wait(); !errors.Is(err, context.Canceled) || !errors.Is(err, driver.ErrNotSent) {
		t.Fatalf("送信前に取り消した離陸の結果は %v でした", err)
	}
	if got := s.Received(); slices.Contains(got, "takeoff") {
		t.Fatalf("取り消した離陸が届きました: %v", got)
	}
}

func TestTakeoffSendStatus(t *testing.T) {
	s := tellotest.NewServer(t)
	d := New(testConfig(s))
	if err := d.Takeoff(t.Context()); !errors.Is(err, ErrNotStarted) || !errors.Is(err, driver.ErrNotSent) {
		t.Fatalf("未接続で離陸した結果は %v でした", err)
	}
	d = startDriver(t, s)
	s.Script("takeoff", "error", "", "")
	if err := d.Takeoff(t.Context()); err == nil || errors.Is(err, driver.ErrNotSent) {
		t.Fatalf("機体が拒否した離陸の結果は %v でした", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	wait := async(t, func() error { return d.Takeoff(ctx) })
	s.Wait(t, "takeoff", 2)
	cancel()
	if err := wait(); !errors.Is(err, context.Canceled) || errors.Is(err, driver.ErrNotSent) {
		t.Fatalf("応答待ちを取り消した離陸の結果は %v でした", err)
	}
	wait = async(t, func() error { return d.Takeoff(t.Context()) })
	s.Wait(t, "takeoff", 3)
	if err := d.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := wait(); !errors.Is(err, ErrNotStarted) || errors.Is(err, driver.ErrNotSent) {
		t.Fatalf("応答待ちの間に通信を閉じた時, 離陸の結果は %v でした", err)
	}
}
