package tello

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/h264"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
	"github.com/yamaoki-lab/MORI/dwr/tello/tellotest"
)

// sink は, 受け取ったものを呼ばれた順に流す driver.Sink.
type sink struct {
	events chan any // driver.LinkState, *dronev1alpha1.RawTelemetry, または frame.
}

// frame は, カメラ camera から受け取った 1 フレーム.
type frame struct {
	camera string
	au     driver.AccessUnit
}

func newSink() *sink { return &sink{events: make(chan any, 1024)} }

func (s *sink) VideoAccessUnit(camera string, au driver.AccessUnit) {
	s.events <- frame{camera, au}
}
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

// videoAddr は, d が映像を受け取るアドレスを返す.
func videoAddr(d *Driver) net.Addr {
	return d.current().receivers[1].conn.LocalAddr()
}

func readVideo(t *testing.T) []byte {
	t.Helper()
	video, err := os.ReadFile("../h264/testdata/single_slice.h264")
	if err != nil {
		t.Fatal(err)
	}
	return video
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
		if elapsed := time.Since(last); elapsed < timeout || elapsed >= 3*timeout {
			t.Errorf("LinkLost が %v 後に届きました. 期待する範囲は %v 以上 %v 未満です", elapsed, timeout, 3*timeout)
		}
		time.Sleep(timeout) // 途絶えたままでも, 繰り返し知らせない.
		got.wantNothing(t)
	}
	if got := New(Config{}).linkTimeout; got != 1024*time.Millisecond {
		t.Errorf("既定の期限は %v でした", got)
	}
}

func TestVideo(t *testing.T) {
	video := readVideo(t)
	splitter := h264.NewSplitter(0)
	want := append(splitter.Push(video, 0), splitter.Flush()...)

	for _, tt := range []struct {
		name       string
		packetSize int
		frames     int
	}{
		{"大きさが分からない時は, 次のフレームが届ききるまで待つ", -1, len(want) - 2},
		{"大きさが分かっている時は, 全てのフレームをすぐに渡す", 1460, len(want)},
		{"0 なら 1460 とみなす", 0, len(want)},
		{"指定した大きさでフレームを分割する", 1000, len(want)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, got := tellotest.NewServer(t), newSink()
			cfg := testConfig(s)
			cfg.VideoPacketSize = tt.packetSize
			d := New(cfg)
			defer d.Stop()
			if err := d.Start(t.Context(), got); err != nil {
				t.Fatal(err)
			}
			before := monotime.Now()
			packetSize := tt.packetSize
			if packetSize <= 0 {
				packetSize = 1460
			}
			s.SendVideo(t, videoAddr(d), video, packetSize)
			for i, want := range want[:tt.frames] {
				f, ok := got.next(t).(frame)
				if !ok || f.camera != d.Cameras()[0].ID || !bytes.Equal(f.au.Data, want.Data) || f.au.Keyframe != want.Keyframe {
					t.Fatalf("カメラ %q のフレーム %d が送信した内容と異なりました", f.camera, i)
				}
				if f.au.ReceivedAt < before || f.au.ReceivedAt > monotime.Now() {
					t.Errorf("frame %d received at %d, want after %d", i, f.au.ReceivedAt, before)
				}
			}
			got.wantNothing(t)
			if err := d.Stop(); err != nil {
				t.Fatal(err)
			}
			got.wantNothing(t) // 区切り終えていないフレームは渡さない.
		})
	}
}

func TestCameras(t *testing.T) {
	want := []driver.Camera{{ID: "front", Codec: dronev1alpha1.VideoCodec_VIDEO_CODEC_H264}}
	if got := New(Config{}).Cameras(); !slices.Equal(got, want) {
		t.Errorf("Cameras = %v, want %v", got, want)
	}
}

// TestForeignAddr は, 機体ではない IP アドレスから届いた状態と映像を無視することを確かめる.
func TestForeignAddr(t *testing.T) {
	s, got := tellotest.NewServer(t), newSink()
	cfg := testConfig(s)
	cfg.VideoPacketSize = 1460
	cfg.Addr = "192.0.2.1:8889" // 説明用のアドレス. 何も送らないように, Start の代わりに open を呼ぶ.
	d := New(cfg)
	defer d.Stop()
	if _, err := d.open(got); err != nil {
		t.Fatal(err)
	}
	s.SendState(t, stateAddr(d), "h:0;")
	s.SendVideo(t, videoAddr(d), readVideo(t), 1460)
	got.wantNothing(t)
}

// TestStopEndsReceivers は, 状態や映像が届き続けていても, Stop が戻った後は sink を呼ばないことを確かめる.
func TestStopEndsReceivers(t *testing.T) {
	s, video := tellotest.NewServer(t), readVideo(t)
	for i := range 20 {
		d := New(testConfig(s))
		entered, release := make(chan struct{}), make(chan struct{})
		slow := &slowSink{sink: newSink(), entered: entered, release: release}
		if err := d.Start(t.Context(), slow); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			s.SendState(t, stateAddr(d), "h:0;")
			s.SendState(t, stateAddr(d), "h:1;")
		} else {
			s.SendVideo(t, videoAddr(d), video, 1460)
		}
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

// slowSink は, 最初の Link または VideoAccessUnit の呼び出しを, release が閉じるまで返さない sink.
type slowSink struct {
	*sink
	once             sync.Once
	entered, release chan struct{}
}

func (s *slowSink) VideoAccessUnit(camera string, au driver.AccessUnit) {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	s.sink.VideoAccessUnit(camera, au)
}

func (s *slowSink) Link(state driver.LinkState) {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	s.sink.Link(state)
}

// TestFailedStartReleasesPorts は, 途中で失敗した Start が, 開いたポートを全て閉じ, sink を呼ばなくなることを確かめる.
func TestFailedStartReleasesPorts(t *testing.T) {
	s, got := tellotest.NewServer(t), newSink()
	ports := freeAddrs(t, 3)
	cfg := Config{Addr: s.Addr(), LocalAddr: ports[0], StateAddr: ports[1], VideoAddr: ports[2]}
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
		got.wantLink(t, driver.LinkLost)
		conns[i].Close()
		for _, conn := range listenAll() {
			conn.Close()
		}
	}

	// 機体が応答しなかった時も, 全て閉じる.
	for _, cmd := range []string{"command"} {
		s.Script(cmd, "")
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if err := New(cfg).Start(ctx, got); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%q に応答が無い時の Start の結果が %v でした", cmd, err)
		}
		s.Wait(t, cmd, 1)
		got.wantLink(t, driver.LinkLost)
		for _, conn := range listenAll() {
			conn.Close()
		}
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

func TestConfiguredReceivers(t *testing.T) {
	s, got := tellotest.NewServer(t), newSink()
	ports := freeAddrs(t, 2)
	cfg := testConfig(s)
	cfg.StateAddr, cfg.VideoAddr = ports[0], ports[1]
	d := New(cfg)
	defer d.Stop()
	if err := d.Start(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	state, err := net.ResolveUDPAddr("udp4", cfg.StateAddr)
	if err != nil {
		t.Fatal(err)
	}
	video, err := net.ResolveUDPAddr("udp4", cfg.VideoAddr)
	if err != nil {
		t.Fatal(err)
	}
	s.SendState(t, state, "h:0;")
	got.wantLink(t, driver.LinkUp)
	got.wantState(t, "h:0;")
	s.SendVideo(t, video, readVideo(t), DefaultVideoPacketSize)
	if _, ok := got.next(t).(frame); !ok {
		t.Fatal("指定した映像ポートからフレームが届きませんでした")
	}
}

func TestLinkClosedAfterContinuousLoss(t *testing.T) {
	const timeout, closeAfter = 60 * time.Millisecond, 160 * time.Millisecond
	s, got := tellotest.NewServer(t), newSink()
	d := New(testConfig(s))
	if d.linkCloseTimeout != 16384*time.Millisecond {
		t.Fatalf("リンク終了までの既定の猶予は %v でした", d.linkCloseTimeout)
	}
	d.linkTimeout, d.linkCloseTimeout = timeout, closeAfter
	defer d.Stop()
	if err := d.Start(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	s.SendState(t, stateAddr(d), "h:0;")
	got.wantLink(t, driver.LinkUp)
	got.wantState(t, "h:0;")
	got.wantLink(t, driver.LinkLost)
	// 途絶が解消したら, 前回の LinkLost からの時間は持ち越さない.
	time.Sleep(closeAfter / 2)
	sent := time.Now()
	s.SendState(t, stateAddr(d), "h:1;")
	got.wantLink(t, driver.LinkUp)
	got.wantState(t, "h:1;")
	got.wantLink(t, driver.LinkLost)
	got.wantLink(t, driver.LinkClosed)
	if elapsed := time.Since(sent); elapsed < timeout+closeAfter {
		t.Fatalf("最後の状態から %v でリンクが終了しました", elapsed)
	}
	if err := d.SendRC(driver.RC{}); !errors.Is(err, driver.ErrNotSent) {
		t.Fatalf("終わったリンクへの RC の結果は %v でした", err)
	}
	s.SendState(t, stateAddr(d), "h:2;")
	got.wantNothing(t)
	if err := d.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := d.Start(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	s.SendState(t, stateAddr(d), "h:3;")
	got.wantLink(t, driver.LinkUp)
	got.wantState(t, "h:3;")
}
