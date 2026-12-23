package tello

import (
	"bytes"
	"errors"
	"net"
	"net/netip"
	"os"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
	"github.com/yamaoki-lab/MORI/dwr/telemetry"
)

// maxDatagram は, UDP のデータグラムの大きさの上限. これだけ読めば, 届いたデータが途中で切れない.
const maxDatagram = 64 << 10

// receiver は, 機体が一方的に送ってくるデータを 1 つのポートで受け取る.
type receiver struct {
	conn *net.UDPConn
	from netip.Addr
	done chan struct{} // 受信 goroutine が終わると閉じる.
	buf  []byte
}

// startReceiver は, 機体から conn に届くデータを受け取る goroutine で run を呼ぶ. run は, read がエラーを返したら戻る.
func (l *link) startReceiver(conn *net.UDPConn, run func(r *receiver)) {
	r := &receiver{conn: conn, from: l.remote.Addr(), done: make(chan struct{}), buf: make([]byte, maxDatagram)}
	l.receivers = append(l.receivers, r)
	go func() {
		defer close(r.done)
		run(r)
	}()
}

// read は, 機体から届いた次のデータグラムを返す. 返した内容は, 次に read を呼ぶまで有効.
// 送信元のポートは決まっていないので, IP アドレスだけで機体かどうかを確かめる.
// エラーは, 閉じられた時の net.ErrClosed と, conn に設定した期限が切れた時の os.ErrDeadlineExceeded だけを返す.
func (r *receiver) read() ([]byte, error) {
	for {
		n, from, err := r.conn.ReadFromUDPAddrPort(r.buf)
		switch {
		case errors.Is(err, net.ErrClosed), errors.Is(err, os.ErrDeadlineExceeded):
			return nil, err
		case err != nil:
			// 一時的なエラーを返す OS があるので, 閉じられるまで続ける.
			time.Sleep(10 * time.Millisecond)
		case from.Addr().Unmap() == r.from:
			return r.buf[:n], nil
		}
	}
}

// receiveState は, conn に届く状態を sink へ渡し始める. 状態が timeout の間届かなければ, つながりが途絶えたことを知らせる.
// 知らせる順番が入れ替わらないように, 途絶えたかどうかの判定も受信 goroutine で行う.
func (l *link) receiveState(conn *net.UDPConn, sink driver.Sink, timeout time.Duration) {
	l.startReceiver(conn, func(r *receiver) {
		up := false
		for {
			state, err := r.read()
			if errors.Is(err, os.ErrDeadlineExceeded) {
				up = false
				conn.SetReadDeadline(time.Time{}) // 次の状態が届くまで待ち続ける.
				sink.Link(driver.LinkLost)
				continue
			}
			if err != nil {
				return
			}
			at := monotime.Now()
			conn.SetReadDeadline(time.Now().Add(timeout))
			if !up {
				up = true
				sink.Link(driver.LinkUp)
			}
			sink.Telemetry(telemetry.Raw(telemetry.FormatTello, at, bytes.Clone(state)))
		}
	})
}
