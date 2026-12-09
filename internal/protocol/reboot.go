// This file sends the reboot command (control class 0x50, sub 0, no payload).
// The camera restarts and its UDP session port changes, so a client has to search
// again afterwards. The record is sent twice, 200 ms apart, like the format record;
// there is no reply. Rebooting is harmless (the camera recovers on its own) and
// needs no confirmation flag, but it only exists here, built through buildGuarded.
package protocol

import (
	"context"
	"time"
)

// rebootGap is the pause between the two reboot records.
const rebootGap = 200 * time.Millisecond

// Reboot restarts the camera. The Conn is useless afterwards: close it.
func (c *Conn) Reboot(ctx context.Context) error {
	req, err := buildGuarded(c.s.id, classReboot, subReboot, nil, false)
	if err != nil {
		return err
	}
	if err := c.s.send(req); err != nil {
		return err
	}
	sleepCtx(ctx, rebootGap)
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.s.send(req)
}
