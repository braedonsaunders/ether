package core

// PlaybackNetwork describes the server-observed source and bandwidth class.
// The empty value preserves the behavior of callers and records predating it.
type PlaybackNetwork string

const (
	PlaybackNetworkLAN       PlaybackNetwork = "lan"
	PlaybackNetworkWAN       PlaybackNetwork = "wan"
	PlaybackNetworkSharedWAN PlaybackNetwork = "shared_wan"
)

// SourceRemote reports source locality independently of bitrate policy.
func (n PlaybackNetwork) SourceRemote(fallback bool) bool {
	switch n {
	case PlaybackNetworkLAN:
		return false
	case PlaybackNetworkWAN, PlaybackNetworkSharedWAN:
		return true
	default:
		return fallback
	}
}

func (c ClientCaps) PlaybackSourceRemote() bool {
	return c.PlaybackNetwork.SourceRemote(c.Remote)
}

// RemoteBandwidth applies the WAN exception only to network bandwidth policy.
func (c ClientCaps) RemoteBandwidth() bool {
	return c.PlaybackNetwork != PlaybackNetworkSharedWAN && c.PlaybackSourceRemote()
}
