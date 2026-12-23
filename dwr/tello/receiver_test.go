package tello

import (
	"context"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
	"github.com/yamaoki-lab/MORI/dwr/tello/tellotest"
)

// sink は, 受け取ったものを呼ばれた順に流す driver.Sink.
type sink struct {
	events chan any // driver.LinkState または *dronev1alpha1.RawTelemetry.
}

func newSink() *sink { return &sink{events: make(chan any, 1024)} }

func (s *sink) VideoAccessUnit(string, driver.AccessUnit) {}
func (s *sink) Telemetry(raw *dronev1alpha1.RawTelemetry) { s.events <- raw }
func (s *sink) Link(state driver.LinkState)               { s.events <- state }

// next は, 次に受け取ったものを返す. 5 秒で届かなければテストを失敗させる.
func (s *sink) next(t *testing.T) any {
	t.Helper()
	select {
	case e := <-s.events:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("5 秒待っても何も届きませんでした")
		return nil
	}
}

func (s *sink) wantLink(t *testing.T, want driver.LinkState) {
	t.Helper()
	if got := s.next(t); got != want {
		t.Fatalf("got %v, want link %v", got, want)
	}
}

func (s *sink) wantState(t *testing.T, want string) *dronev1alpha1.RawTelemetry {
	t.Helper()
	got, ok := s.next(t).(*dronev1alpha1.RawTelemetry)
	if !ok || string(got.GetPayload()) != want {
		t.Fatalf("got %v, want state %q", got, want)
	}
	return got
}

// wantNothing は, 少し待っても何も届かないことを確かめる.
func (s *sink) wantNothing(t *testing.T) {
	t.Helper()
	select {
	case e := <-s.events:
		t.Errorf("unexpected %v", e)
	case <-time.After(50 * time.Millisecond):
	}
}

// stateAddr は, d が状態を受け取るアドレスを返す.
func stateAddr(d *Driver) net.Addr {
	return d.current().receivers[0].conn.LocalAddr()
}

func TestState(t *testing.T) {
	s, got := tellotest.NewServer(t), newSink()
	d := New(testConfig(s))
	defer d.Stop()
	if err := d.Start(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	got.wantNothing(t)

	before := monotime.Now()
	s.SendState(t, stateAddr(d), "bat:87;\r\n")
	got.wantLink(t, driver.LinkUp)
	first := got.wantState(t, "bat:87;\r\n")
	if first.GetFormat() != "tello.state" || first.GetSchemaVersion() != 1 {
		t.Errorf("format = %s/v%d", first.GetFormat(), first.GetSchemaVersion())
	}
	if at := monotime.Time(first.GetReceiveMonoNs()); at < before || at > monotime.Now() {
		t.Errorf("received at %d, want after %d", at, before)
	}

	// つながっている間は, Link を呼ばない. 前に渡した内容は, 次の状態で書き換わらない.
	s.SendState(t, stateAddr(d), "bat:86;\r\n")
	got.wantState(t, "bat:86;\r\n")
	if string(first.GetPayload()) != "bat:87;\r\n" {
		t.Errorf("first payload changed to %q", first.GetPayload())
	}
}

// TestLinkLost は, 状態が途絶えた時と戻った時に, それぞれ 1 回だけ知らせることを確かめる.
func TestLinkLost(t *testing.T) {
	const timeout = 200 * time.Millisecond
	s, got := tellotest.NewServer(t), newSink()
	d := New(testConfig(s))
	d.linkTimeout = timeout
	defer d.Stop()
	if err := d.Start(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s.SendState(t, stateAddr(d), "h:0;")
		got.wantLink(t, driver.LinkUp)
		got.wantState(t, "h:0;")
		// 期限は, 最初ではなく最後の状態から数える.
		time.Sleep(timeout / 2)
		last := time.Now()
		s.SendState(t, stateAddr(d), "h:1;")
		got.wantState(t, "h:1;")
		got.wantLink(t, driver.LinkLost)
		if elapsed := time.Since(last); elapsed < timeout {
			t.Errorf("lost after %v, want at least %v", elapsed, timeout)
		}
		time.Sleep(timeout) // 途絶えたままでも, 繰り返し知らせない.
		got.wantNothing(t)
	}
	if got := New(Config{}).linkTimeout; got != time.Second {
		t.Errorf("default timeout = %v, want 1s", got)
	}
}

// TestStateFromForeignAddr は, 機体ではない IP アドレスから届いた状態を無視することを確かめる.
func TestStateFromForeignAddr(t *testing.T) {
	s, got := tellotest.NewServer(t), newSink()
	cfg := testConfig(s)
	cfg.Addr = "192.0.2.1:8889" // 説明用のアドレス. 何も送らないように, Start の代わりに open を呼ぶ.
	d := New(cfg)
	defer d.Stop()
	if _, err := d.open(got); err != nil {
		t.Fatal(err)
	}
	s.SendState(t, stateAddr(d), "h:0;")
	got.wantNothing(t)
}

// TestStopEndsReceivers は, 状態が届き続けていても, Stop が戻った後は sink を呼ばないことを確かめる.
func TestStopEndsReceivers(t *testing.T) {
	s := tellotest.NewServer(t)
	for range 20 {
		d := New(testConfig(s))
		entered, release := make(chan struct{}), make(chan struct{})
		slow := &slowSink{sink: newSink(), entered: entered, release: release}
		if err := d.Start(t.Context(), slow); err != nil {
			t.Fatal(err)
		}
		addr := stateAddr(d)
		s.SendState(t, addr, "h:0;")
		s.SendState(t, addr, "h:1;")
		<-entered
		closed := d.current().closed
		stop := async(t, d.Stop)
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("Stop がソケットを閉じませんでした")
		}
		time.Sleep(time.Millisecond) // 待たずに戻る Stop なら, この間に戻る.
		close(release)
		if err := stop(); err != nil {
			t.Fatal(err)
		}
		n := len(slow.events)
		if n == 0 {
			t.Fatal("Stop が呼び出し中の sink を待たずに戻りました")
		}
		time.Sleep(time.Millisecond)
		if got := len(slow.events); got != n {
			t.Fatalf("Stop の後に sink が %d 回呼ばれました", got-n)
		}
	}
}

// slowSink は, 最初の Link を, release が閉じるまで戻さない sink.
type slowSink struct {
	*sink
	entered, release chan struct{}
}

func (s *slowSink) Link(state driver.LinkState) {
	close(s.entered)
	<-s.release
	s.sink.Link(state)
}

// TestFailedStartReleasesPorts は, 途中で失敗した Start が, 開いたポートを全て閉じ, sink を呼ばなくなることを確かめる.
func TestFailedStartReleasesPorts(t *testing.T) {
	s, got := tellotest.NewServer(t), newSink()
	ports := freeAddrs(t, 2)
	cfg := Config{Addr: s.Addr(), LocalAddr: ports[0], StateAddr: ports[1]}
	listenAll := func() (conns []net.PacketConn) {
		t.Helper()
		for _, addr := range ports {
			conn, err := net.ListenPacket("udp4", addr)
			if err != nil {
				t.Fatalf("%s が閉じられていません: %v", addr, err)
			}
			conns = append(conns, conn)
		}
		return conns
	}

	// どのポートが使われていても, 他のポートは閉じる.
	for i := range ports {
		conns := listenAll()
		for j, conn := range conns {
			if j != i {
				conn.Close()
			}
		}
		if err := New(cfg).Start(t.Context(), got); err == nil {
			t.Fatalf("%s が使われているのに, Start が成功しました", ports[i])
		}
		conns[i].Close()
		for _, conn := range listenAll() {
			conn.Close()
		}
	}

	// 機体が応答しなかった時も, 全て閉じる.
	s.Script("command", slices.Repeat([]string{""}, 100)...)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := New(cfg).Start(ctx, got); err == nil {
		t.Fatal("応答が無いのに, Start が成功しました")
	}
	conns := listenAll()
	defer func() {
		for _, conn := range conns {
			conn.Close()
		}
	}()
	s.SendState(t, conns[1].LocalAddr(), "h:0;")
	got.wantNothing(t)
}

// freeAddrs は, 空いているローカルのアドレスを n 個返す.
func freeAddrs(t *testing.T, n int) (addrs []string) {
	t.Helper()
	for range n {
		conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		addrs = append(addrs, conn.LocalAddr().String())
	}
	return addrs
}
