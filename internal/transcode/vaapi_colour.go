package transcode

// tonemapx is the processor reference, including when no mastering data
// is present. Keep its default peak. On the Jellyfin OpenCL filter the
// closest measured match uses the brightest channel and a fixed 1000-nit
// signal (10 times the 100-nit SDR reference), including HLG and dim films.
const (
	toneCurve     = "tonemap=hable:desat=0"
	sdrTags       = ":t=bt709:m=bt709:p=bt709"
	processorTone = "tonemapx=" + toneCurve + sdrTags + ":format=yuv420p"
)

func openCLTone(peak, tags bool) string {
	filter := "tonemap_opencl=" + toneCurve + ":format=nv12"
	if tags {
		filter += sdrTags
	}
	if peak {
		filter += ":tonemap_mode=max:peak=10"
	}
	return filter
}

// Recheck only verdicts whose candidate list included OpenCL.
func openCLToneVariant(peak bool) string {
	if peak {
		return ":max-peak10"
	}
	return ""
}
