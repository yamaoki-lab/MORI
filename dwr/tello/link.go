package tello

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// link は, Start から Stop までの, 機体とのコマンドのやり取り.
type link struct {
	conn   *net.UDPConn
	remote netip.AddrPort
	closed chan struct{} // close で閉じる.
	done   chan struct{} // 受信の goroutine が終わると閉じる.
	once   sync.Once

	mu      sync.Mutex
	pending *call // 応答を待っている命令. 無ければ nil.
}

// call は, 応答を待っている命令 1 つ.
type call struct {
	reply chan string // 容量は 1. 最初の応答だけを受け取る.
}

func newLink(conn *net.UDPConn, remote netip.AddrPort) *link {
	remote = netip.AddrPortFrom(remote.Addr().Unmap(), remote.Port())
	l := &link{conn: conn, remote: remote, closed: make(chan struct{}), done: make(chan struct{})}
	go l.receive()
	return l
}

// close は, ソケットを閉じ, 受信の goroutine の終了を待つ. 応答を待っている命令は ErrNotStarted を返す.
func (l *link) close() error {
	var err error
	l.once.Do(func() {
		close(l.closed)
		err = l.conn.Close()
	})
	<-l.done
	return err
}

// connect は, 機体を SDK のモードにする. 応答が無ければ, ctx が終わるまで interval ごとに送り直す.
func (l *link) connect(ctx context.Context, interval time.Duration) error {
	for {
		attempt, cancel := context.WithTimeout(ctx, interval)
		err := l.request(attempt, "command")
		if err != nil && !errors.Is(err, ErrNotStarted) {
			<-attempt.Done() // すぐに失敗した時も, 間隔を空ける.
		}
		cancel()
		if err == nil || errors.Is(err, ErrNotStarted) || ctx.Err() != nil {
			return err
		}
	}
}

// request は, cmd を送って応答を待つ. 応答にはどの命令への応答かが書かれていないので, 並行して呼んではならない.
func (l *link) request(ctx context.Context, cmd string) error {
	c := &call{reply: make(chan string, 1)}
	l.mu.Lock()
	l.pending = c
	l.mu.Unlock()
	defer l.finish()
	if err := l.send(cmd); err != nil {
		return err
	}

	select {
	case reply := <-c.reply:
		if reply != "ok" {
			return &ReplyError{Command: cmd, Reply: reply}
		}
		return nil
	case <-l.closed:
		return ErrNotStarted
	case <-ctx.Done():
		return fmt.Errorf("tello: %s の応答がありません: %w", cmd, ctx.Err())
	}
}

func (l *link) finish() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending = nil
}

func (l *link) send(cmd string) error {
	_, err := l.conn.WriteToUDPAddrPort([]byte(cmd), l.remote)
	if errors.Is(err, net.ErrClosed) {
		return ErrNotStarted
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
