package control

import (
	"context"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
)

func (c *Controller) notifyRC() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// nextRC は, 次の期限切れと再送のうち早い方を返す. mu をロックした状態で呼ぶ.
func (c *Controller) nextRC() time.Time {
	if !c.active {
		return time.Time{}
	}
	if c.resend.IsZero() || (!c.expires.IsZero() && c.expires.Before(c.resend)) {
		return c.expires
	}
	return c.resend
}

func (c *Controller) runRC() {
	for {
		c.mu.Lock()
		next := c.nextRC()
		c.mu.Unlock()
		var timer *time.Timer
		var due <-chan time.Time
		if !next.IsZero() {
			timer = time.NewTimer(time.Until(next))
			due = timer.C
		}
		select {
		case <-c.done:
			if timer != nil {
				timer.Stop()
			}
			return
		case <-c.wake:
			if timer != nil {
				timer.Stop()
			}
		case <-due:
			c.sendDueRC()
		}
	}
}

func (c *Controller) sendDueRC() {
	c.rcMu.Lock()
	defer c.rcMu.Unlock()
	c.mu.Lock()
	next := c.nextRC()
	now := time.Now()
	if next.IsZero() || now.Before(next) {
		c.mu.Unlock()
		return
	}
	if !c.expires.IsZero() && !now.Before(c.expires) {
		c.rc = driver.RC{}
		c.expires = time.Time{}
	}
	rc := c.rc
	c.resend = now.Add(c.rcInterval)
	c.mu.Unlock()
	// UDP の送信などが失敗しても, 次の再送まで続ける.
	c.driver.SendRC(rc)
}

// stopWithNeutralRC は, 送信中の RC が戻ってから 0 を送る. Stop で新しい RC は既に禁止されている.
func (c *Controller) stopWithNeutralRC() error {
	ctx, cancel := context.WithTimeout(context.Background(), stopRCGrace)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.rcMu.Lock()
		defer c.rcMu.Unlock()
		if ctx.Err() == nil {
			c.driver.SendRC(driver.RC{})
		}
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	err := c.driver.Stop()
	<-done
	return err
}
