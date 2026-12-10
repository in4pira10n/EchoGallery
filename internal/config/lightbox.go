package config

// normalizeLightboxElements stores only hidden controls. Missing keys retain the default visibility.
func normalizeLightboxElements(elements map[string]bool) map[string]bool {
	if len(elements) == 0 {
		return nil
	}
	var hidden map[string]bool
	for _, id := range [...]string{
		"filename", "zoom", "fit", "slideshow_interval", "slideshow_loop",
		"bookmarks", "favorite", "share", "more", "slideshow",
		"previous", "next", "video_progress", "touch_playback", "volume_feedback",
		"info_format", "info_captured", "info_dimensions", "info_ratio", "info_size", "info_camera", "info_aperture", "info_shutter", "info_iso", "info_focal", "info_orientation", "info_location", "info_uploader", "info_codec", "info_framerate",
	} {
		if visible, ok := elements[id]; ok && !visible {
			if hidden == nil {
				hidden = make(map[string]bool)
			}
			hidden[id] = false
		}
	}
	return hidden
}
