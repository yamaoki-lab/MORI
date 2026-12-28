package fleet

import (
	"context"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/control"
	"github.com/yamaoki-lab/MORI/dwr/driver"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/telemetry"
)

const reconnectDelay = 4096 * time.Millisecond

// run は, 接続の開始と再接続を一箇所で行う. 受信の goroutine から Stop は呼ばない.
func (e *aircraft) run() {
	defer close(e.done)
	defer func() {
		if sink, ok := e.sink.(interface{ EndGeneration() }); ok {
			sink.EndGeneration()
		}
	}()
	defer e.operations.Wait()
	defer func() { e.control.Stop() }()
	leaseDone := make(chan struct{})
	go func() { defer close(leaseDone); e.runLease() }()
	defer func() { <-leaseDone }()
	f := e.fleet
	if f.options.SinkFor != nil {
		e.sink = f.options.SinkFor(e.state.Id, e.state.GenerationId)
	}
	close(e.sinkReady)
	for e.ctx.Err() == nil {
		f.mu.Lock()
		e.restarting, e.sdkReady, e.linkUp, e.linkClosed = false, false, false, false
		e.reconnectAt = time.Now().Add(reconnectDelay)
		e.setConnection(connecting)
		f.mu.Unlock()
		ctx, cancel := context.WithTimeout(e.ctx, reconnectDelay)
		err := e.driver.Start(ctx, e)
		cancel()
		f.mu.Lock()
		e.sdkReady = err == nil && !e.linkClosed
		if err != nil && !e.linkClosed {
			e.linkUp = false
			e.reconnectAt = time.Now().Add(reconnectDelay)
			e.setConnection(lost)
			if !e.closing {
				e.linkFailed()
			}
		} else if e.linkUp {
			e.setConnection(connected)
		} else if e.state.ConnectionState == connecting {
			e.reconnectAt = time.Now().Add(reconnectDelay)
		}
		f.mu.Unlock()
		if !e.waitReconnect() {
			return
		}
		if e.linkClosed {
			// 古い通信への再送が新しい通信に届かないよう, 送信ループも作り直す.
			e.control.Stop()
			f.mu.Lock()
			e.control = control.New(e.driver, nil)
			f.mu.Unlock()
		} else {
			e.driver.Stop()
		}
	}
}

func (e *aircraft) waitReconnect() bool {
	f := e.fleet
	for {
		f.mu.Lock()
		next := e.reconnectAt
		if e.state.ConnectionState == connected || e.possibleFlight {
			next = time.Time{}
		}
		if !next.IsZero() && !time.Now().Before(next) && !e.closing {
			e.restarting, e.sdkReady, e.linkUp = true, false, false
			e.setConnection(lost)
			f.mu.Unlock()
			return true
		}
		f.mu.Unlock()
		var timer *time.Timer
		var due <-chan time.Time
		if !next.IsZero() {
			timer = time.NewTimer(time.Until(next))
			due = timer.C
		}
		select {
		case <-e.ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return false
		case <-e.wake:
		case <-due:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (e *aircraft) notify() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// setConnection は, fleet.mu を保持して呼ぶ.
func (e *aircraft) setConnection(state pb.ConnectionState) {
	if !e.closing && e.state.ConnectionState != state {
		e.state.ConnectionState = state
		e.fleet.changed(e)
	}
	e.notify()
}

func (e *aircraft) Link(state driver.LinkState) {
	f := e.fleet
	f.mu.Lock()
	if !e.closing && !e.restarting && !e.linkClosed {
		switch state {
		case driver.LinkUp:
			e.linkUp = true
			if e.sdkReady {
				e.setConnection(connected)
			}
		case driver.LinkLost:
			e.linkUp = false
			if e.state.ConnectionState != lost {
				e.reconnectAt = time.Now().Add(reconnectDelay)
			}
			e.setConnection(lost)
			e.linkFailed()
		case driver.LinkClosed:
			e.linkClosed, e.linkUp, e.sdkReady = true, false, false
			if e.state.ConnectionState != lost {
				e.reconnectAt = time.Now().Add(reconnectDelay)
			}
			e.flightEpoch++
			e.control.LinkClosed()
			e.revoke(time.Now(), ErrLease)
			e.state.ConnectionState = lost
			e.setGrounded()
		}
	}
	f.mu.Unlock()
	if e.sink != nil {
		e.sink.Link(state)
	}
}

func (e *aircraft) Telemetry(raw *pb.RawTelemetry) {
	if t, err := telemetry.Convert(raw); err == nil {
		e.observeTelemetry(t)
	}
	if e.sink != nil {
		e.sink.Telemetry(raw)
	}
}
func (e *aircraft) VideoAccessUnit(camera string, au driver.AccessUnit) {
	if e.sink != nil {
		e.sink.VideoAccessUnit(camera, au)
	}
}
func (e *aircraft) VideoReady(camera string, ready bool) {
	if sink, ok := e.sink.(driver.VideoStatusSink); ok {
		sink.VideoReady(camera, ready)
	}
}
