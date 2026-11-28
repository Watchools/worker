package scan

import (
	"path"
	"strings"
)

// contentTypes is the video extension allowlist the scanner indexes and the
// LAN server serves, with the Content-Type sent for each. The server never
// sniffs: an explicit map keeps players from guessing.
var contentTypes = map[string]string{
	".mkv":  "video/x-matroska",
	".mp4":  "video/mp4",
	".m4v":  "video/x-m4v",
	".avi":  "video/x-msvideo",
	".mov":  "video/quicktime",
	".webm": "video/webm",
	".ts":   "video/mp2t",
	".m2ts": "video/mp2t",
	".mpg":  "video/mpeg",
	".mpeg": "video/mpeg",
	".wmv":  "video/x-ms-wmv",
	".flv":  "video/x-flv",
}

// subtitleTypes is the sidecar subtitle extension allowlist, with the
// Content-Type the LAN server sends once it has turned the file into UTF-8.
var subtitleTypes = map[string]string{
	".srt": "text/plain; charset=utf-8",
	".ass": "text/plain; charset=utf-8",
	".ssa": "text/plain; charset=utf-8",
	".vtt": "text/vtt; charset=utf-8",
}

const fallbackContentType = "application/octet-stream"

// IsSubtitle reports whether name carries an allowlisted sidecar subtitle
// extension, ignoring case.
func IsSubtitle(name string) bool {
	_, ok := subtitleTypes[extension(name)]

	return ok
}

// SubtitleContentType returns the UTF-8 Content-Type for a subtitle name,
// or application/octet-stream when the extension is not on the allowlist.
func SubtitleContentType(name string) string {
	if contentType, ok := subtitleTypes[extension(name)]; ok {
		return contentType
	}

	return fallbackContentType
}

// IsVideo reports whether name carries an allowlisted video extension,
// ignoring case.
func IsVideo(name string) bool {
	_, ok := contentTypes[extension(name)]

	return ok
}

// ContentType returns the Content-Type for name's extension, or
// application/octet-stream when the extension is not on the allowlist.
func ContentType(name string) string {
	if contentType, ok := contentTypes[extension(name)]; ok {
		return contentType
	}

	return fallbackContentType
}

func extension(name string) string {
	return strings.ToLower(path.Ext(name))
}
