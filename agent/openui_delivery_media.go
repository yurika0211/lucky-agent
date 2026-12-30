package agent

import (
	"io"
	"mime"
	"net/http"
	"os"

	toolkit "github.com/yurika0211/luckyagent-tools"
)

// The hint is optional. Never open a model-provided path or expose the
// artifact URL to the widget. Unindexed and ambiguous formats stay files.
func fileSendPreviewKind(p fileSendOpenUIPayload) string {
	typ, _, err := mime.ParseMediaType(p.MimeType)
	if err != nil || p.FileSize <= 0 {
		return ""
	}
	switch typ {
	case "image/png", "image/jpeg", "image/webp", "image/gif", "video/mp4", "video/webm", "audio/mpeg", "audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wave":
	default:
		return ""
	}
	path, e, err := toolkit.ResolveDeliverablePath(p.DeliverableID)
	if err != nil || e.ID != p.DeliverableID || e.SHA256 == "" || e.FileURL != p.FileURL ||
		e.FileName != p.FileName || e.FileSize != p.FileSize || e.MimeType != p.MimeType {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != e.FileSize {
		return ""
	}
	var b [512]byte
	n, err := io.ReadFull(f, b[:])
	if err != nil && err != io.ErrUnexpectedEOF {
		return ""
	}
	return fileSendMediaSignature(typ, b[:n])
}

func fileSendMediaSignature(typ string, header []byte) string {
	detected := http.DetectContentType(header)
	switch typ {
	case "audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wave":
		if detected == "audio/wave" {
			return "audio"
		}
	case "audio/mpeg":
		if detected == typ {
			return "audio"
		}
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		if detected == typ {
			return "image"
		}
	case "video/mp4", "video/webm":
		if detected == typ {
			return "video"
		}
	}
	return ""
}
