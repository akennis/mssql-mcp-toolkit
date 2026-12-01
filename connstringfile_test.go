package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConnFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "conn.txt")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConnStringFileIsRead(t *testing.T) {
	const want = "Server=host;Database=Sales;User Id=u;Password=p"
	for name, content := range map[string]string{
		"plain":           want,
		"trailing CRLF":   want + "\r\n",
		"BOM and padding": "\uFEFF  " + want + "\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := loadConfig([]string{"--conn-string-file=" + writeConnFile(t, content), "--tool-prefix=sales"})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.connString != want {
				t.Errorf("connString = %q, want %q", cfg.connString, want)
			}
		})
	}
}

// The file stands in for --conn-string, so the database name it names still
// drives the --tool-prefix suggestion.
func TestConnStringFileFeedsThePrefixSuggestion(t *testing.T) {
	_, err := loadConfig([]string{"--conn-string-file=" + writeConnFile(t, "Server=host;Database=Sales;Password=secret")})
	if err == nil || !strings.Contains(err.Error(), "--tool-prefix=sales") {
		t.Errorf("error = %v, want a --tool-prefix=sales suggestion", err)
	}
}

func TestConnStringFileErrors(t *testing.T) {
	const secret = "Password=hunter2"
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"both flags", []string{"--conn-string=Server=a", "--conn-string-file=" + writeConnFile(t, "Server=b")}, "not both"},
		{"missing file", []string{"--conn-string-file=" + filepath.Join(t.TempDir(), "nope.txt")}, "--conn-string-file"},
		{"empty file", []string{"--conn-string-file=" + writeConnFile(t, " \r\n")}, "is empty"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := loadConfig(append(c.args, "--tool-prefix=x"))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, want it to mention %q", err, c.want)
			}
			if err != nil && strings.Contains(err.Error(), secret) {
				t.Errorf("error leaks the file's contents: %v", err)
			}
		})
	}
}
