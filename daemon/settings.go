package main

import (
	"errors"
	"time"
)

// On/off settings in the I-167's first system register. Its menus change
// these bits in the same register, and store it the same way, as an answer
// to a system write query does, so they are written like ECO mode (see
// eco.go): the last broadcast registers with a single bit changed.

type systemSetting struct {
	bit  uint16
	name string
}

var (
	settingAutobalance      = systemSetting{tsAutobalanceBit, "autobalance"}
	settingSupplyDiagnostic = systemSetting{tsSupplyDiagnosticBit, "supply diagnostic"}
)

type pendingSetting struct {
	setting  systemSetting
	want     bool
	created  time.Time
	sentAt   time.Time
	attempts int
	dones    []func(error)
}

// SetSystemSetting queues a change. done works as for SetEcoMode.
func (c *Controller) SetSystemSetting(s systemSetting, on bool, done func(error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.tsRegs) != 28 {
		done(errors.New("the I-167 has not been heard yet, try again shortly"))
		return
	}
	inFlight := false
	if w := c.settingWrites[s.bit]; w != nil {
		if w.want == on {
			w.dones = append(w.dones, done) // wait for the one already queued
			return
		}
		inFlight = !w.sentAt.IsZero()
		c.finishSetting(w, errors.New("superseded by a newer change"))
	}
	// A replaced change that was already sent may still take effect, so
	// then the new one is sent whatever the I-167 last reported.
	if !inFlight && u16(c.tsRegs, 0)&s.bit != 0 == on {
		done(nil)
		return
	}
	c.settingWrites[s.bit] = &pendingSetting{setting: s, want: on, created: time.Now(), dones: []func(error){done}}
	c.log("%s %v queued", s.name, on)
}

func (c *Controller) finishSetting(w *pendingSetting, err error) {
	delete(c.settingWrites, w.setting.bit)
	for _, d := range w.dones {
		d(err)
	}
}

// settingsFlag returns 0x80 when a setting change should be flagged.
func (c *Controller) settingsFlag(now time.Time) byte {
	c.settingsTick(now)
	for _, w := range c.settingWrites {
		if w.sentAt.IsZero() || now.Sub(w.sentAt) >= writeResendAfter {
			return 0x80
		}
	}
	return 0
}

// settingsTick fails changes that have waited too long.
func (c *Controller) settingsTick(now time.Time) {
	for _, w := range c.settingWrites {
		if now.Sub(w.created) > writeTimeout {
			c.log("%s change timed out (%d attempts)", w.setting.name, w.attempts)
			c.finishSetting(w, errors.New("the I-167 did not confirm the change"))
		}
	}
}

// putSettings sets the bits of all waiting changes in a copy of the registers.
func (c *Controller) putSettings(regs []byte) {
	for bit, w := range c.settingWrites {
		v := u16(regs, 0) &^ bit
		if w.want {
			v |= bit
		}
		regs[0], regs[1] = byte(v>>8), byte(v)
	}
}

func (c *Controller) settingsSent(now time.Time) {
	for _, w := range c.settingWrites {
		w.sentAt = now
		w.attempts++
		c.log("sent %s %v, attempt %d", w.setting.name, w.want, w.attempts)
	}
}

// confirmSettings completes changes the I-167 reports as made.
func (c *Controller) confirmSettings(reg0 uint16) {
	for bit, w := range c.settingWrites {
		if !w.sentAt.IsZero() && reg0&bit != 0 == w.want {
			c.log("%s %v confirmed after %.0f s", w.setting.name, w.want, time.Since(w.created).Seconds())
			c.finishSetting(w, nil)
		}
	}
}
