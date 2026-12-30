package main

// Result of the supply diagnostic ("Framledningstemp. kontroll").
//
// The X-165 has no supply sensor. It judges from how much heat the rooms ask
// for: "low" when a room has been in demand for 24 hours without a break,
// "high" when no room has needed much more than 40 % of the time for 24
// hours. The results are two bits in its status register, 29 (hex), which it
// sends along with the average and outdoor temperatures. Found in the X-165's
// firmware; Uponor's gateway software reads the same two bits
// (VMAS_REGMAP).
const (
	ctrlSupplyHighBit = 0x0002
	ctrlSupplyLowBit  = 0x0004
	ctrlCoolingBit    = 0x1000 // the X-165 does not check while cooling
)

func (c *Controller) onControllerStatus(v uint16) {
	c.ctrlStatus = &v
	if c.updateSupply() {
		c.pub("system", c.system)
	}
}

// updateSupply sets the two results; returns true if either changed. With
// the check off the X-165 clears both bits, which would look like "no
// problem", so they are unknown (nil) then.
func (c *Controller) updateSupply() bool {
	var high, low *bool
	if on := c.system.SupplyDiagnostic; on != nil && *on && c.ctrlStatus != nil && *c.ctrlStatus&ctrlCoolingBit == 0 {
		h, l := *c.ctrlStatus&ctrlSupplyHighBit != 0, *c.ctrlStatus&ctrlSupplyLowBit != 0
		high, low = &h, &l
	}
	changed := false
	for _, s := range []struct {
		dst  **bool
		v    *bool
		name string
	}{
		{&c.system.SupplyTempHigh, high, "high"},
		{&c.system.SupplyTempLow, low, "low"},
	} {
		was, is := *s.dst != nil && **s.dst, s.v != nil && *s.v
		if was != is {
			c.log("supply temperature %s alarm: %v", s.name, is)
		}
		if (*s.dst == nil) != (s.v == nil) || was != is {
			*s.dst, changed = s.v, true
		}
	}
	return changed
}
