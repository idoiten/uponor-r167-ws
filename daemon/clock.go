package main

import (
	"errors"
	"fmt"
	"time"
)

// The I-167's clock.
//
// The I-167 broadcasts its clock in its FF 17 frame, registers 8-10:
//
//	reg 8   (year-2000)<<7 | month<<3 | weekday (Monday = 0)
//	reg 9   day<<11 | hour<<6 | minute
//	reg 10  seconds
//
// Uponor's I-167 firmware accepts these registers in the answer to a system
// write query but never uses them, so the clock cannot be set. The modified
// firmware (version .29) sets it when the high byte of reg 10 is clockMark.
//
// The mark must never be sent to an I-167 with Uponor's firmware: it would
// stay in reg 10 and be broadcast to the controller. The version in reg 2
// is therefore checked both when a change is queued and when it is sent.
const (
	clockMark        = 0xA5
	clockFirmware    = 0x29 // low byte of reg 2 (Uponor's own is 0x21)
	clockTolerance   = 4 * time.Second
	clockSettleAfter = 10 * time.Second // the first frames may just echo our answer
	clockLayout      = "2006-01-02T15:04:05"
)

// Clock is published for every FF 17 frame, as message type "clock".
type Clock struct {
	Time string `json:"time"` // local time as shown on the I-167
}

type pendingClock struct {
	base     time.Time // wall clock to set, as of created
	created  time.Time
	sentAt   time.Time
	attempts int
	done     func(error)
}

// want is the time the I-167 should show at now.
func (w *pendingClock) want(now time.Time) time.Time { return w.base.Add(now.Sub(w.created)) }

func clockSettable(regs []byte) bool { return len(regs) == 28 && regs[5] == clockFirmware }

// panelClock decodes the clock; the result is a wall clock without a zone.
func panelClock(regs []byte) (time.Time, bool) {
	if len(regs) != 28 {
		return time.Time{}, false
	}
	d, t, s := u16(regs, 16), u16(regs, 18), int(u16(regs, 20))
	year, month, day := 2000+int(d>>7&0x7F), int(d>>3&0x0F), int(t>>11)
	hour, minute := int(t>>6&0x1F), int(t&0x3F)
	if month < 1 || month > 12 || day < 1 || hour > 23 || minute > 59 || s > 59 {
		return time.Time{}, false
	}
	return time.Date(year, time.Month(month), day, hour, minute, s, 0, time.UTC), true
}

// putClock writes t with the mark into a copy of the system registers.
func putClock(regs []byte, t time.Time) {
	d := uint16(t.Year()-2000)<<7 | uint16(t.Month())<<3 | uint16((int(t.Weekday())+6)%7)
	m := uint16(t.Day())<<11 | uint16(t.Hour())<<6 | uint16(t.Minute())
	s := uint16(clockMark)<<8 | uint16(t.Second())
	for i, v := range []uint16{d, m, s} {
		regs[16+2*i], regs[17+2*i] = byte(v>>8), byte(v)
	}
}

// SetClock queues a change of the I-167's clock to the local time value
// (clockLayout), counted from now. done works as for SetEcoMode.
func (c *Controller) SetClock(value string, done func(error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, err := time.Parse(clockLayout, value)
	if err != nil || t.Year() < 2026 || t.Year() > 2099 {
		done(fmt.Errorf("invalid time %q", value))
		return
	}
	if len(c.tsRegs) != 28 {
		done(errors.New("the I-167 has not been heard yet, try again shortly"))
		return
	}
	if !clockSettable(c.tsRegs) {
		done(errors.New("the I-167's firmware cannot set the clock from the R-167"))
		return
	}
	if c.clockWrite != nil {
		c.finishClock(errors.New("superseded by a newer clock change"))
	}
	c.clockWrite = &pendingClock{base: t, created: time.Now(), done: done}
	c.log("clock change to %s queued", value)
}

func (c *Controller) finishClock(err error) {
	w := c.clockWrite
	c.clockWrite = nil
	w.done(err)
}

// clockFlag returns 0x80 when a clock change should be flagged.
func (c *Controller) clockFlag(now time.Time) byte {
	c.clockTick(now)
	w := c.clockWrite
	if w == nil || !w.sentAt.IsZero() && now.Sub(w.sentAt) < writeResendAfter {
		return 0
	}
	return 0x80
}

// clockTick fails a clock change that has waited too long.
func (c *Controller) clockTick(now time.Time) {
	if w := c.clockWrite; w != nil && now.Sub(w.created) > writeTimeout {
		c.log("clock change timed out (%d attempts)", w.attempts)
		c.finishClock(errors.New("the I-167 did not confirm the new time"))
	}
}

// onClock handles the clock in an FF 17 frame (already in tsRegs).
func (c *Controller) onClock(now time.Time) {
	t, ok := panelClock(c.tsRegs)
	if !ok {
		return
	}
	c.pub("clock", Clock{Time: t.Format(clockLayout)})
	w := c.clockWrite
	if w == nil || w.sentAt.IsZero() || now.Sub(w.sentAt) < clockSettleAfter {
		return
	}
	if diff := t.Sub(w.want(now)); diff >= -clockTolerance && diff <= clockTolerance {
		c.log("clock change confirmed, the I-167 shows %s", t.Format(clockLayout))
		c.finishClock(nil)
	}
}
