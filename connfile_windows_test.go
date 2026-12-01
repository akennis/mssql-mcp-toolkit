//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A real UNC path, and the same file as an smb:// URL, both read through the
// \\localhost\<drive>$ admin share. Skipped where that share is not reachable.
func TestConnStringFileReadsUNCAndSMBOnWindows(t *testing.T) {
	const want = "Server=host;Database=Sales"
	local := filepath.Join(t.TempDir(), "conn.txt")
	if err := os.WriteFile(local, []byte(want+"\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	abs, err := filepath.Abs(local)
	if err != nil {
		t.Fatal(err)
	}
	vol := filepath.VolumeName(abs) // "C:"
	if len(vol) != 2 || vol[1] != ':' {
		t.Skipf("temp dir %s is not on a drive letter", abs)
	}
	share := strings.ToLower(vol[:1]) + "$"
	rest := strings.TrimPrefix(abs, vol+`\`)
	unc := `\\localhost\` + share + `\` + rest
	if _, err := os.Stat(unc); err != nil {
		t.Skipf("admin share not reachable: %v", err)
	}
	smb := "smb://localhost/" + share + "/" + strings.ReplaceAll(rest, `\`, "/")

	for _, p := range []string{unc, smb} {
		got, err := readConnStringFile(p)
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		if got != want {
			t.Errorf("%s: got %q, want %q", p, got, want)
		}
	}
}
