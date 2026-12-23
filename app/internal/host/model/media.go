package model

import "strings"

// AudioMIME maps portable audio format names to wire MIME types.
func AudioMIME(format string) string {
	switch strings.ToLower(format) {
	case "mp3":
		return "audio/mpeg"
	case "wav", "flac", "aac", "aiff", "ogg":
		return "audio/" + strings.ToLower(format)
	}
	return ""
}

// VideoMIME maps portable video format names to wire MIME types.
func VideoMIME(format string) string {
	switch strings.ToLower(format) {
	case "mov":
		return "video/quicktime"
	case "webm", "mp4":
		return "video/" + strings.ToLower(format)
	}
	return ""
}
