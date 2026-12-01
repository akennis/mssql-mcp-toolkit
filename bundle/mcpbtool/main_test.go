package main

import (
	"archive/zip"
	"debug/macho"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestZipModesAndNames(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"manifest.json", "server/darwin/tool", "tools/a/b.yaml"} {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(p), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "x.mcpb")
	if err := writeZip(out, dir, []string{"server/darwin/tool"}); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.OpenReader(out)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	want := map[string]os.FileMode{"manifest.json": 0o644, "server/darwin/tool": 0o755, "tools/a/b.yaml": 0o644}
	for _, f := range zr.File {
		m, ok := want[f.Name]
		if !ok {
			t.Errorf("unexpected entry %q", f.Name)
			continue
		}
		if f.CreatorVersion>>8 != 3 {
			t.Errorf("%s: creator %d, want 3 (Unix)", f.Name, f.CreatorVersion>>8)
		}
		if got := f.Mode().Perm(); got != m {
			t.Errorf("%s: mode %v, want %v", f.Name, got, m)
		}
		delete(want, f.Name)
	}
	if len(want) > 0 {
		t.Errorf("missing entries: %v", want)
	}
}

func TestZipRejectsMissingExec(t *testing.T) {
	if err := writeZip(filepath.Join(t.TempDir(), "x.mcpb"), t.TempDir(), []string{"server/nope"}); err == nil {
		t.Error("want an error for an -exec path that is not in the directory")
	}
}

// Cross-compiles a tiny program for both Mac architectures and merges them.
func TestFatFromGoBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds two binaries")
	}
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "go.mod"), []byte("module hello\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var thin []string
	for _, arch := range []string{"amd64", "arm64"} {
		out := filepath.Join(t.TempDir(), "hello-"+arch)
		cmd := exec.Command("go", "build", "-o", out, ".")
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "GOOS=darwin", "GOARCH="+arch, "CGO_ENABLED=0")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build %s: %v\n%s", arch, err, b)
		}
		thin = append(thin, out)
	}
	fat := filepath.Join(t.TempDir(), "hello")
	if err := makeFat(fat, thin); err != nil {
		t.Fatal(err)
	}
	ff, err := macho.OpenFat(fat)
	if err != nil {
		t.Fatal(err)
	}
	defer ff.Close()
	cpus := map[macho.Cpu]bool{}
	for _, a := range ff.Arches {
		cpus[a.Cpu] = true
		if a.Offset%(1<<a.Align) != 0 {
			t.Errorf("%v slice at %d is not %d-aligned", a.Cpu, a.Offset, 1<<a.Align)
		}
	}
	if !cpus[macho.CpuAmd64] || !cpus[macho.CpuArm64] {
		t.Errorf("arches = %v, want amd64 and arm64", cpus)
	}
	if err := makeFat(filepath.Join(t.TempDir(), "dup"), []string{thin[0], thin[0]}); err == nil {
		t.Error("want an error for two slices of one architecture")
	}
}
