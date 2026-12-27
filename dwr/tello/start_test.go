package tello

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/tello/tellotest"
)

func TestEmergencyWhileConnecting(t *testing.T) {
	s := tellotest.NewServer(t)
	s.Script("command", "")
	d := New(testConfig(s))
	d.connectInterval = time.Minute
	defer d.Stop()
	start := async(t, func() error { return d.Start(t.Context(), nil) })
	s.Wait(t, "command", 1)
	if err := async(t, d.Emergency)(); err != nil {
		t.Fatalf("command の応答を待っている間に Emergency が失敗しました: %v", err)
	}
	s.Wait(t, "emergency", 1)
	if err := d.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := start(); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("停止後の Start の結果は %v でした", err)
	}
}

func TestVideoRetriesDuringFlightCommand(t *testing.T) {
	for _, command := range []string{"takeoff", "land"} {
		t.Run(command, func(t *testing.T) {
			s := tellotest.NewServer(t)
			s.Script("streamon", "")
			s.Script(command, "")
			d := New(testConfig(s))
			d.connectInterval = 40 * time.Millisecond
			defer d.Stop()
			video := &videoSink{newSink(), make(chan bool, 4)}
			if err := d.Start(t.Context(), video); err != nil {
				t.Fatal(err)
			}
			s.Wait(t, "streamon", 1)
			send := d.Takeoff
			if command == "land" {
				send = d.Land
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			flight := async(t, func() error { return send(ctx) })
			s.Wait(t, command, 1)
			// 応答を保留し, 少なくとも 2 回の再試行の機会を作る.
			<-time.After(2 * d.connectInterval)
			got := s.Received()
			if slices.Contains(got[slices.Index(got, command)+1:], "streamon") {
				t.Fatalf("操縦の応答を待っている間に streamon が送られました: %q", got)
			}
			s.Send("ok")
			if err := flight(); err != nil {
				t.Fatalf("%s への ok が受理されませんでした: %v", command, err)
			}
			s.Wait(t, "streamon", 2)
			for _, want := range []bool{false, true} {
				select {
				case got := <-video.ready:
					if got != want {
						t.Fatalf("映像開始の通知は %v でした. 期待値は %v です", got, want)
					}
				case <-ctx.Done():
					t.Fatal("再送後の映像開始が通知されませんでした")
				}
			}
		})
	}
}

type blockingVideoSink struct {
	*sink
	ready   chan bool
	release <-chan struct{}
}

func (s *blockingVideoSink) VideoReady(_ string, ready bool) {
	s.ready <- ready
	<-s.release
}

func TestStopJoinsVideoNotification(t *testing.T) {
	s := tellotest.NewServer(t)
	s.Script("streamon", "")
	d := New(testConfig(s))
	d.connectInterval = time.Minute
	t.Cleanup(func() { d.Stop() })
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	video := &blockingVideoSink{newSink(), make(chan bool, 4), release}
	if err := d.Start(t.Context(), video); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-video.ready:
		if got {
			t.Fatal("機体の応答前に映像開始が通知されました")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("映像の開始待ちが通知されませんでした")
	}
	l := d.current()
	stopped := make(chan error, 1)
	go func() { stopped <- d.Stop() }()
	select {
	case <-l.done:
	case <-time.After(5 * time.Second):
		t.Fatal("停止中に応答の受信が終了しませんでした")
	}
	select {
	case <-stopped:
		t.Fatal("映像の通知が戻る前に Stop が戻りました")
	case <-time.After(20 * time.Millisecond):
	}
	unblock()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("映像の通知が戻っても Stop が戻りませんでした")
	}
	select {
	case got := <-video.ready:
		t.Fatalf("終了時に映像の状態 %v が通知されました", got)
	default:
	}
}

func TestSecondStartDoesNotReportLinkLost(t *testing.T) {
	d := startDriver(t, tellotest.NewServer(t))
	l := d.current()
	got := newSink()
	if err := d.Start(t.Context(), got); !errors.Is(err, errAlreadyStarted) {
		t.Fatalf("2 回目の Start の結果は %v でした", err)
	}
	got.wantNothing(t)
	if d.current() != l {
		t.Fatal("2 回目の Start で既存の接続が変わりました")
	}
}

func TestStartAgainAfterFailure(t *testing.T) {
	s := tellotest.NewServer(t)
	s.Script("command", "")
	d := New(testConfig(s))
	d.connectInterval = time.Minute
	defer d.Stop()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	start := async(t, func() error { return d.Start(ctx, nil) })
	s.Wait(t, "command", 1)
	cancel()
	if err := start(); !errors.Is(err, context.Canceled) {
		t.Fatalf("最初の Start の結果は %v でした", err)
	}
	retry, cancelRetry := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelRetry()
	if err := d.Start(retry, nil); err != nil {
		t.Fatalf("同じ Driver の Start を再試行できませんでした: %v", err)
	}
	s.Wait(t, "command", 2)
}

func TestStopWhileVideoPending(t *testing.T) {
	s := tellotest.NewServer(t)
	s.Script("streamon", "")
	d := New(testConfig(s))
	d.connectInterval = time.Minute
	defer d.Stop()
	video := &videoSink{newSink(), make(chan bool, 4)}
	if err := d.Start(t.Context(), video); err != nil {
		t.Fatal(err)
	}
	s.Wait(t, "streamon", 1)
	if err := d.Stop(); err != nil {
		t.Fatal(err)
	}
	if len(video.ready) != 1 || <-video.ready {
		t.Fatal("streamon の応答なしで停止した時は映像の開始待ちだけが通知される必要があります")
	}
}
