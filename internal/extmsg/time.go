package extmsg

import "time"

var timeNow = newHook(func() time.Time {
	return time.Now().UTC()
})
