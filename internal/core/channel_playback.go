package core

// PreloadsChannelSource reports a request for a larger source of a scheduled programme.
func (c ClientCaps) PreloadsChannelSource() bool {
	return c.BroadcastBitrateKbps > 0 && c.BroadcastPreloadSource
}

// ChannelPreloadMaxHeight is zero for ordinary playback, 1080 for SDR
// preload, and 2160 for the qualified 4K source and HDR conversion path.
func (c ClientCaps) ChannelPreloadMaxHeight() int {
	if !c.PreloadsChannelSource() {
		return 0
	}
	if c.BroadcastSourceMaxHeight == 2160 {
		return 2160
	}
	return 1080
}

// OpensReadyUHDChannelSource reports a tune that already selected an exact
// native 4K candidate from local readiness evidence.
func (c ClientCaps) OpensReadyUHDChannelSource() bool {
	return c.BroadcastReadyRelease != "" && c.ChannelPreloadMaxHeight() == 2160
}

// ChannelSourceBitrateLimit is the ordinary source limit during tune and recovery.
func (c ClientCaps) ChannelSourceBitrateLimit() int {
	if c.PreloadsChannelSource() {
		return 0
	}
	return c.BroadcastBitrateKbps
}
