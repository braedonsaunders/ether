package caps

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/clientreg"
	"github.com/braedonsaunders/ether/internal/core"
)

// Mobile reports whether the client is a phone or tablet.
func Mobile(caps core.ClientCaps) bool {
	return clientreg.Mobile(caps)
}

// AndroidMobile reports whether the Android phone and tablet fallback applies.
func AndroidMobile(caps core.ClientCaps) bool {
	return clientreg.AndroidMobile(caps)
}

// UHDDecoder reports whether the codec indicates UHD decoding capability.
func UHDDecoder(codec string) bool {
	return clientreg.UHDDecoder(codec)
}

// DecoderLevelHeight estimates a standard video height from a codec level.
func DecoderLevelHeight(codec string, level int) int {
	return clientreg.DecoderLevelHeight(codec, level)
}

// JellyfinPlayer reports whether product is a known Jellyfin player: one of
// Jellyfin's own apps ("Jellyfin Web", "Jellyfin Android") or one the client
// registry lists. Tools such as Jellyseerr and Jellystat are not.
func JellyfinPlayer(product string) bool {
	product = strings.TrimSpace(product)
	return len(product) > 9 && strings.EqualFold(product[:9], "jellyfin ") ||
		clientreg.AppFor("jellyfin", clientreg.Identity{Product: product}) != ""
}
