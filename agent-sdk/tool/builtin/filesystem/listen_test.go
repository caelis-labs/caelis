package filesystem

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox/host"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

func TestListenLocalClip(t *testing.T) {
	dir := t.TempDir()
	rt, err := host.New(host.Config{CWD: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	reader, err := NewListen(rt)
	if err != nil {
		t.Fatal(err)
	}
	call := tool.Call{Name: ListenToolName, Input: []byte(`{"path":"clip.wav"}`)}
	for _, tc := range []struct {
		data []byte
		mime string
	}{
		{[]byte("RIFF....WAVEfmt "), "audio/wav"},
		{[]byte("ID3..........."), "audio/mpeg"},
		{[]byte("plain text"), ""},
		{append([]byte("RIFF....WAVE"), make([]byte, maxListenBytes)...), ""},
	} {
		if err := os.WriteFile(filepath.Join(dir, "clip.wav"), tc.data, 0600); err != nil {
			t.Fatal(err)
		}
		res, err := reader.Call(t.Context(), call)
		if tc.mime == "" {
			if err == nil {
				t.Fatal("invalid or oversized data accepted")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		clip, ok := res.Content[1].(tool.Audio)
		if !ok || clip.MIMEType != tc.mime || !bytes.Equal(clip.Data, tc.data) {
			t.Fatal("audio bytes or type changed")
		}
	}
}
