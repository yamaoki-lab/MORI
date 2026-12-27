package tello

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
)

// link は, Start から Stop までの, 機体との通信.
type link struct {
	conn        *net.UDPConn
	remote      netip.AddrPort
	closed      chan struct{} // close で閉じる.
	controlDone chan struct{} // LinkClosed を知らせる前に閉じる.
	done        chan struct{} // 応答を受信する goroutine が終わると閉じる.
	once        sync.Once
	ready       chan struct{} // command に ok が返った時に閉じる.
	videoDone   chan struct{} // streamon の再送処理の終了時に閉じる.

	// receivers は, 応答の他に機体から届くものを受け取る処理. newLink の直後にだけ足す.
	receivers []*receiver

	mu      sync.Mutex
	pending *call // 応答を待っている命令. 無ければ nil.
}

// call は, 応答を待っている命令 1 つ.
type call struct {
	command    string
	reply      chan string   // 容量は 1. 最初の応答だけを受け取る.
	superseded chan struct{} // 他の命令が割り込むと閉じる.
}

func newLink(conn *net.UDPConn, remote netip.AddrPort) *link {
	remote = netip.AddrPortFrom(remote.Addr().Unmap(), remote.Port())
	l := &link{conn: conn, remote: remote, closed: make(chan struct{}), controlDone: make(chan struct{}), done: make(chan struct{}), ready: make(chan struct{}), videoDone: make(chan struct{})}
	go l.receive()
	return l
}

// close は, 全てのソケットを閉じ, 全ての受信 goroutine の終了を待つ. 応答を待っている命令は ErrNotStarted を返す.
func (l *link) close() error {
	var err error
	l.once.Do(func() {
		l.mu.Lock()
		close(l.closed)
		l.mu.Unlock()
		err = l.conn.Close()
		for _, r := range l.receivers {
			err = errors.Join(err, r.conn.Close())
		}
	})
	<-l.done
	<-l.videoDone
	for _, r := range l.receivers {
		<-r.done
	}
	return err
}

func (l *link) started() bool {
	select {
	case <-l.ready:
		return true
	default:
		return false
	}
}

// startVideo は, command の成功後に映像の送信を始める. Stop まで再試行できる.
func (l *link) startVideo(sink driver.Sink, interval time.Duration) {
	defer close(l.videoDone)
	select {
	case <-l.closed:
		return
	case <-l.ready:
	}
	status, ok := sink.(driver.VideoStatusSink)
	if ok {
		status.VideoReady(cameraID, false)
	}
	if l.retry(context.Background(), "streamon", interval) == nil && ok {
		status.VideoReady(cameraID, true)
	}
}

// retry は, cmd を送って応答を待つ. "ok" が返らなければ, ctx が終わるまで interval ごとに送り直す.
func (l *link) retry(ctx context.Context, cmd string, interval time.Duration) error {
	for {
		attempt, cancel := context.WithTimeout(ctx, interval)
		err := l.request(attempt, cmd, false)
		if err == nil || errors.Is(err, ErrNotStarted) || (cmd == "command" && errors.Is(err, ErrNoRoute)) {
			cancel()
			return err
		}
		select {
		case <-attempt.Done(): // すぐに失敗した時も, 間隔を空ける.
		case <-l.closed:
			cancel()
			return ErrNotStarted
		}
		cancel()
		if ctx.Err() != nil {
			return err
		}
	}
}

// request は, cmd を送って応答を待つ. 他の命令が応答を待っている時は, urgent なら割り込み, そうでなければ ErrBusy を返す.
func (l *link) request(ctx context.Context, cmd string, urgent bool) error {
	c := &call{command: cmd, reply: make(chan string, 1), superseded: make(chan struct{})}
	l.mu.Lock()
	if err := ctx.Err(); err != nil {
		l.mu.Unlock()
		return fmt.Errorf("%w: %w", driver.ErrNotSent, err)
	}
	// 映像の応答待ちよりも操縦を優先する. streamon は他の命令を打ち切らない.
	if l.pending != nil && !urgent && !(cmd == "takeoff" && l.pending.command == "streamon") {
		l.mu.Unlock()
		return fmt.Errorf("%w: %w", driver.ErrNotSent, ErrBusy)
	}
	l.supersede(c)
	// ロックしたまま送り, 送る順番と pending の順番を揃える.
	err := l.send(cmd)
	l.mu.Unlock()
	defer l.finish(c)
	if err != nil {
		return err
	}

	select {
	case reply := <-c.reply:
		if reply != "ok" {
			return &ReplyError{Command: cmd, Reply: reply}
		}
		return nil
	case <-c.superseded:
		return ErrSuperseded
	case <-l.closed:
		return ErrNotStarted
	case <-l.controlDone:
		return ErrNotStarted
	case <-ctx.Done():
		return fmt.Errorf("tello: %s の応答がありません: %w", cmd, ctx.Err())
	}
}

// emergency は, 応答を待っている命令に割り込んで緊急停止を送る. 応答は待たない.
func (l *link) emergency() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.supersede(nil)
	return l.send("emergency")
}

// supersede は, 応答を待っている命令を打ち切り, c に置き換える. l.mu をロックして呼ぶ.
func (l *link) supersede(c *call) {
	if l.pending != nil {
		close(l.pending.superseded)
	}
	l.pending = c
}

func (l *link) finish(c *call) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pending == c {
		l.pending = nil
	}
}

func (l *link) send(cmd string) error {
	select {
	case <-l.controlDone:
		return fmt.Errorf("%w: %w", driver.ErrNotSent, ErrNotStarted)
	default:
	}
	_, err := l.conn.WriteToUDPAddrPort([]byte(cmd), l.remote)
	if errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("%w: %w", driver.ErrNotSent, ErrNotStarted)
	}
	return sendError(cmd, err)
}

func sendError(cmd string, err error) error {
	// Windows の UDP は, Go の POSIX 互換値と異なる Winsock の値を返す.
	if errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.Errno(10051)) || errors.Is(err, syscall.Errno(10065)) {
		return fmt.Errorf("%w: %w: %s: %w", driver.ErrNotSent, ErrNoRoute, cmd, err)
	}
	if err != nil {
		return fmt.Errorf("tello: %s を送れませんでした: %w", cmd, err)
	}
	return nil
}

// receive は, 機体からの応答を, 待っている命令へ渡す. 待っている命令が無い時の応答は捨てる.
func (l *link) receive() {
	defer close(l.done)
	buf := make([]byte, 1500)
	for {
		n, from, err := l.conn.ReadFromUDPAddrPort(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// 宛先に届かなかったことが受信のエラーとして返る OS があるので, 閉じられるまで続ける.
			select {
			case <-l.closed:
				return
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		if netip.AddrPortFrom(from.Addr().Unmap(), from.Port()) != l.remote {
			continue
		}
		reply := strings.TrimSpace(string(buf[:n]))
		l.mu.Lock()
		if l.pending != nil {
			select {
			case l.pending.reply <- reply:
			default:
			}
		}
		l.mu.Unlock()
	}
}
