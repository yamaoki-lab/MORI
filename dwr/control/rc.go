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
	if c.groundNeutral {
		return time.Now()
	}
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
	if c.groundNeutral {
		c.groundNeutral = false
		c.mu.Unlock()
		c.sendGroundNeutral()
		return
	}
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
	c.writeRC(rc)
}

// writeRC は, rcMu を保持して呼ぶ. 送信に失敗しても, 最後に送れた操作は上書きしない.
func (c *Controller) writeRC(rc driver.RC) error {
	err := c.driver.SendRC(rc)
	if err == nil {
		c.lastRC = rc
	}
	return err
}

// sendGroundNeutral は, rcMu を保持して呼ぶ. 最後に送れた操作が 0 でなければ 0 の送信を 1 回試みる.
func (c *Controller) sendGroundNeutral() {
	if c.lastRC != (driver.RC{}) {
		c.writeRC(driver.RC{})
	}
}

// stopWithNeutralRC は, 送信中の RC が戻ってから 0 を送る. Stop で新しい RC は既に禁止されている.
func (c *Controller) stopWithNeutralRC(active bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), stopRCGrace)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.rcMu.Lock()
		defer c.rcMu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if active {
			c.writeRC(driver.RC{})
		} else {
			c.sendGroundNeutral()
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
