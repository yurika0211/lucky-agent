package agent

import (
	"encoding/json"
	"mime"
	"os"
	"path/filepath"
	"testing"

	toolkit "github.com/yurika0211/luckyagent-tools"
)

func TestFileSendMediaBinding(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".luckyagent", "workspace")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Exercise the WAV type returned by some system MIME databases without
	// replacing the host's normal .wav mapping for other tests.
	if err := mime.AddExtensionType(".vndwav", "audio/vnd.wave"); err != nil {
		t.Fatal(err)
	}
	registry := toolkit.NewRegistry()
	registry.Register(toolkit.FileSendTool())
	for _, tc := range []struct{ name, content, want string }{
		{"pic.png", "\x89PNG\r\n\x1a\n", "image"},
		{"audio.wav", "RIFF\x04\x00\x00\x00WAVE", "audio"},
		{"audio.vndwav", "RIFF\x04\x00\x00\x00WAVE", "audio"},
		{"bad.vndwav", "<html>not audio</html>", ""},
		{"clip.mp4", "\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isommp42", "video"},
		{"bad.png", "<html>not an image</html>", ""},
		{"page.svg", "<svg/>", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, tc.name)
			if err := os.WriteFile(path, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			raw, err := registry.Call("file_send", map[string]any{"path": path})
			if err != nil {
				t.Fatal(err)
			}
			delta, kept := takeOrBuildOpenUIDelta("file_send", raw, "android")
			if delta == nil || raw != kept {
				t.Fatal("lost delivery")
			}
			state := delta.Nodes[0].Props["initial_state"].(map[string]any)
			if got, _ := state["preview_kind"].(string); got != tc.want {
				t.Fatalf("preview=%q want %q mime=%v", got, tc.want, state["mime_type"])
			}
			var p fileSendOpenUIPayload
			if err := json.Unmarshal([]byte(raw), &p); err != nil {
				t.Fatal(err)
			}
			if p.MimeType == "audio/vnd.wave" {
				mismatch := p
				mismatch.MimeType = "audio/wav"
				if fileSendPreviewKind(mismatch) != "" {
					t.Fatal("accepted MIME alias different from the registered value")
				}
			}
			p.FileSize++
			if fileSendPreviewKind(p) != "" {
				t.Fatal("accepted mismatched size")
			}
			p.FileSize--
			p.DeliverableID = "0000000000000000"
			if fileSendPreviewKind(p) != "" {
				t.Fatal("accepted unknown id")
			}
		})
	}
}
