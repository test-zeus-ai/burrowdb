package apis

import "time"

// SetBridgeTimingForTest shortens the realtime bridge's timers and returns the function that puts them back.
func SetBridgeTimingForTest(heartbeat, validFor, sendTimeout, liveness time.Duration) (restore func()) {
	h, v, s, l := RealtimeHeartbeatEvery, RealtimeChannelValidFor, bridgeSendTimeout, listenLivenessEvery
	RealtimeHeartbeatEvery, RealtimeChannelValidFor, bridgeSendTimeout, listenLivenessEvery = heartbeat, validFor, sendTimeout, liveness
	return func() {
		RealtimeHeartbeatEvery, RealtimeChannelValidFor, bridgeSendTimeout, listenLivenessEvery = h, v, s, l
	}
}

// RetryRead and SetReadRetryBudgetForTest expose the read retry to the tests.
var RetryRead = retryRead

func SetReadRetryBudgetForTest(d time.Duration) (restore func()) {
	old := ReadRetryBudget
	ReadRetryBudget = d
	return func() { ReadRetryBudget = old }
}
