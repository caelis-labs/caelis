package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRepairChatGPTConfirmedBackup(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "providers", "chatgpt")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "auth.json")
	var out bytes.Buffer
	run := func(extra ...string) error {
		return Run(t.Context(), append([]string{"repair-chatgpt", "--store-dir", root}, extra...), strings.NewReader(""), &out, &out)
	}
	for _, raw := range []string{`{"version":2,"host_id":[]}`, `{"host_id":"valid","version":1}`, "{secret-fixture"} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if run() == nil {
			t.Fatal("no confirmation")
		}
		if raw != "{secret-fixture" && run("--confirm") == nil {
			t.Fatal("replaced protected record")
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != raw {
			t.Fatal("record changed")
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
		if run("--confirm") == nil {
			t.Fatal("unsafe permissions accepted")
		}
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := run("--confirm"); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "quarantine-*", "auth.json"))
	if err != nil || len(files) != 1 {
		t.Fatal("missing backup")
	}
	if data, err := os.ReadFile(files[0]); err != nil || string(data) != "{secret-fixture" || strings.Contains(out.String(), "secret-fixture") {
		t.Fatal("backup or redaction failed")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("active record left")
	}
}
