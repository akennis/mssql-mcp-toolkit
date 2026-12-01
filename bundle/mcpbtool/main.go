// Command mcpbtool does the two packaging steps build-bundle.ps1 cannot do
// reliably from Windows PowerShell:
//
//	mcpbtool fat -o OUT IN...
//	    Merges thin Mach-O executables (e.g. darwin/amd64 and darwin/arm64 Go
//	    builds) into one universal binary, like `lipo -create`.
//
//	mcpbtool zip -o OUT.mcpb [-exec REL]... DIR
//	    Zips DIR with forward-slash entry names and Unix permissions: 0755 for
//	    each -exec path (relative to DIR), 0644 for everything else. Without
//	    the Unix mode an extracted macOS binary is not executable.
package main

import (
	"archive/zip"
	"debug/macho"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: mcpbtool fat|zip ...")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "fat":
		err = runFat(os.Args[2:])
	case "zip":
		err = runZip(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "mcpbtool:", err)
		os.Exit(1)
	}
}

func runFat(args []string) error {
	fs := flag.NewFlagSet("fat", flag.ContinueOnError)
	out := fs.String("o", "", "output path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" || fs.NArg() < 2 {
		return errors.New("usage: mcpbtool fat -o OUT IN IN...")
	}
	return makeFat(*out, fs.Args())
}

type slice struct {
	cpu    macho.Cpu
	subCpu uint32
	align  uint32 // log2
	data   []byte
}

// makeFat writes a universal Mach-O file holding each input as one slice,
// then reopens it to check every architecture is present.
func makeFat(out string, inputs []string) error {
	var slices []slice
	seen := map[macho.Cpu]string{}
	for _, in := range inputs {
		f, err := macho.Open(in)
		if err != nil {
			return fmt.Errorf("%s: %w", in, err)
		}
		cpu, sub := f.Cpu, f.SubCpu
		signed := hasCodeSignature(f)
		f.Close()
		// macOS refuses to run an arm64 binary without at least an ad-hoc
		// signature. Go's linker adds one; a stripped or patched build may not.
		if cpu == macho.CpuArm64 && !signed {
			return fmt.Errorf("%s: arm64 binary has no code signature", in)
		}
		if prev, dup := seen[cpu]; dup {
			return fmt.Errorf("%s and %s are both %v", prev, in, cpu)
		}
		seen[cpu] = in
		data, err := os.ReadFile(in)
		if err != nil {
			return err
		}
		align := uint32(12) // 4 KiB pages
		if cpu == macho.CpuArm64 {
			align = 14 // 16 KiB pages
		}
		slices = append(slices, slice{cpu, sub, align, data})
	}
	sort.Slice(slices, func(i, j int) bool { return slices[i].cpu < slices[j].cpu })

	const headerSize, archSize = 8, 20
	offset := uint32(headerSize + archSize*len(slices))
	offsets := make([]uint32, len(slices))
	for i, s := range slices {
		a := uint32(1) << s.align
		offset = (offset + a - 1) &^ (a - 1)
		offsets[i] = offset
		offset += uint32(len(s.data))
	}

	buf := make([]byte, offset)
	be := binary.BigEndian
	be.PutUint32(buf[0:], macho.MagicFat)
	be.PutUint32(buf[4:], uint32(len(slices)))
	for i, s := range slices {
		h := buf[headerSize+archSize*i:]
		be.PutUint32(h[0:], uint32(s.cpu))
		be.PutUint32(h[4:], s.subCpu)
		be.PutUint32(h[8:], offsets[i])
		be.PutUint32(h[12:], uint32(len(s.data)))
		be.PutUint32(h[16:], s.align)
		copy(buf[offsets[i]:], s.data)
	}
	if err := os.WriteFile(out, buf, 0o755); err != nil {
		return err
	}

	ff, err := macho.OpenFat(out)
	if err != nil {
		return fmt.Errorf("checking %s: %w", out, err)
	}
	defer ff.Close()
	if len(ff.Arches) != len(slices) {
		return fmt.Errorf("checking %s: %d slices, want %d", out, len(ff.Arches), len(slices))
	}
	return nil
}

// hasCodeSignature reports whether f carries an LC_CODE_SIGNATURE load command.
func hasCodeSignature(f *macho.File) bool {
	const lcCodeSignature = 0x1d
	for _, l := range f.Loads {
		raw := l.Raw()
		if len(raw) >= 4 && f.ByteOrder.Uint32(raw) == lcCodeSignature {
			return true
		}
	}
	return false
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func runZip(args []string) error {
	fs := flag.NewFlagSet("zip", flag.ContinueOnError)
	out := fs.String("o", "", "output path")
	var execs multiFlag
	fs.Var(&execs, "exec", "path relative to DIR to mark executable (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" || fs.NArg() != 1 {
		return errors.New("usage: mcpbtool zip -o OUT [-exec REL]... DIR")
	}
	return writeZip(*out, fs.Arg(0), execs)
}

// writeZip archives dir into out. Entry names use "/" and every entry records
// a Unix mode, so macOS extracts -exec paths as executables.
func writeZip(out, dir string, execs []string) error {
	execSet := map[string]bool{}
	for _, e := range execs {
		execSet[filepath.ToSlash(filepath.Clean(e))] = true
	}

	f, err := os.Create(out)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	walkErr := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := fs.FileMode(0o644)
		if execSet[name] {
			mode = 0o755
			delete(execSet, name)
		}
		h := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: info.ModTime()}
		h.SetMode(mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			return err
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		_, err = io.Copy(w, src)
		src.Close()
		return err
	})
	if err := errors.Join(walkErr, zw.Close(), f.Close()); err != nil {
		os.Remove(out)
		return err
	}
	if len(execSet) > 0 {
		os.Remove(out)
		for e := range execSet {
			return fmt.Errorf("-exec %s: not found under %s", e, dir)
		}
	}
	return nil
}
