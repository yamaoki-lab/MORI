package tello

import (
	"bytes"
	"errors"
	"net"
	"net/netip"
	"os"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/h264"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
	"github.com/yamaoki-lab/MORI/dwr/telemetry"
)

// maxDatagram は, UDP のデータグラムの大きさの上限. これだけ読めば, 届いたデータが途中で切れない.
const maxDatagram = 64 << 10

// videoReadBuffer は, 映像を受け取るソケットの受信バッファの大きさ. 受信 goroutine がしばらく動けなくても, 取りこぼさないようにする.
const videoReadBuffer = 1 << 20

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

// receiveState は, conn に届く状態を sink へ渡す. 状態が timeout の間届かなければ LinkLost を知らせる.
// 復帰せず closeAfter が経過したら LinkClosed を知らせ, この通信では操作の受付を再開しない.
// 知らせる順番が入れ替わらないように, 途絶えたかどうかの判定も受信 goroutine で行う.
func (l *link) receiveState(conn *net.UDPConn, sink driver.Sink, timeout, closeAfter time.Duration) {
	l.startReceiver(conn, func(r *receiver) {
		if sink == nil {
			return
		}
		var status driver.LinkState
		defer func() {
			if !l.started() && status != driver.LinkLost && status != driver.LinkClosed {
				sink.Link(driver.LinkLost)
			}
		}()
		for {
			state, err := r.read()
			if errors.Is(err, os.ErrDeadlineExceeded) {
				if status == driver.LinkLost {
					status = driver.LinkClosed
					close(l.controlDone)
					sink.Link(status)
					return
				}
				status = driver.LinkLost
				conn.SetReadDeadline(time.Now().Add(closeAfter))
				sink.Link(status)
				continue
			}
			if err != nil {
				return
			}
			at := monotime.Now()
			conn.SetReadDeadline(time.Now().Add(timeout))
			if status != driver.LinkUp {
				status = driver.LinkUp
				sink.Link(status)
			}
			sink.Telemetry(telemetry.Raw(telemetry.FormatTello, at, bytes.Clone(state)))
		}
	})
}

// receiveVideo は, conn に届く映像をフレームに区切り, sink へ渡し始める. packetSize は, h264.NewSplitter に渡す.
// 閉じられた時に区切り終えていないフレームは, 最後まで届いたかどうか分からないので捨てる.
func (l *link) receiveVideo(conn *net.UDPConn, sink driver.Sink, packetSize int) {
	conn.SetReadBuffer(videoReadBuffer) // OS の上限を超えて断られても, 既定の大きさで受け取れる.
	l.startReceiver(conn, func(r *receiver) {
		if sink == nil {
			return
		}
		splitter := h264.NewSplitter(packetSize)
		for {
			packet, err := r.read()
			if err != nil {
				return
			}
			for _, au := range splitter.Push(packet, monotime.Now()) {
				sink.VideoAccessUnit(cameraID, au)
			}
		}
	})
}
