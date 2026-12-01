package main

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseSMBURL(t *testing.T) {
	cases := []struct {
		in   string
		want smbPath
	}{
		{"smb://fileserver/mcp$/schooltool.conn", smbPath{host: "fileserver", share: "mcp$", rest: []string{"schooltool.conn"}}},
		{"SMB://fileserver/mcp%24/sub%20dir/st.conn", smbPath{host: "fileserver", share: "mcp$", rest: []string{"sub dir", "st.conn"}}},
		{"smb://al@fs.example.local//share//a.conn", smbPath{user: "al", host: "fs.example.local", share: "share", rest: []string{"a.conn"}}},
	}
	for _, c := range cases {
		got, err := parseSMBURL(c.in)
		if err != nil {
			t.Errorf("%s: %v", c.in, err)
			continue
		}
		if !reflect.DeepEqual(*got, c.want) {
			t.Errorf("%s: got %+v, want %+v", c.in, *got, c.want)
		}
	}
}

func TestParseSMBURLRejects(t *testing.T) {
	for in, want := range map[string]string{
		"smb://fileserver/share":          "smb://server/share/path",
		"smb:///share/a.conn":             "no server name",
		"smb://u:hunter2@fs/share/a.conn": "password",
		"smb://fs/share/../other/a.conn":  ". and ..",
		"smb://fs/share/a.conn?x=1":       "query",
	} {
		_, err := parseSMBURL(in)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want it to mention %q", in, err, want)
		}
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: error repeats the password: %v", in, err)
		}
	}
}

func TestResolveConnStringPathPassesPlainPathsThrough(t *testing.T) {
	for _, goos := range []string{"windows", "darwin", "linux"} {
		for _, p := range []string{`\\fileserver\mcp$\st.conn`, `C:\mcp\st.conn`, "/etc/mcp/st.conn"} {
			got, err := resolveConnStringPath(goos, p)
			if err != nil || got != p {
				t.Errorf("%s %s: got %q, %v; want it unchanged", goos, p, got, err)
			}
		}
	}
}

func TestResolveConnStringPathWindowsMakesUNC(t *testing.T) {
	got, err := resolveConnStringPath("windows", "smb://fileserver/mcp%24/sub/st.conn")
	if err != nil {
		t.Fatal(err)
	}
	if want := `\\fileserver\mcp$\sub\st.conn`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestResolveConnStringPathLinuxRefusesSMB(t *testing.T) {
	if _, err := resolveConnStringPath("linux", "smb://fs/share/a.conn"); err == nil {
		t.Error("want an error: there is no smb:// mount support on linux")
	}
}

const sampleMounts = `/dev/disk3s1s1 on / (apfs, sealed, local, read-only, journaled)
devfs on /dev (devfs, local, nobrowse)
//albert@fileserver.example.local/mcp%24 on /Volumes/mcp$ (smbfs, nodev, nosuid, mounted by albert)
//albert@otherserver/Shared%20Docs on /Volumes/Shared Docs-1 (smbfs, nodev, nosuid, mounted by albert)
map auto_home on /System/Volumes/Data/home (autofs, automounted, nobrowse)
`

func TestParseSMBMounts(t *testing.T) {
	cases := []struct {
		host, share, want string
	}{
		{"fileserver.example.local", "mcp$", "/Volumes/mcp$"},
		{"FILESERVER", "MCP$", "/Volumes/mcp$"},                  // short name, other case
		{"otherserver", "Shared Docs", "/Volumes/Shared Docs-1"}, // spaces, suffixed mount point
		{"fileserver.other.local", "mcp$", ""},                   // different FQDN
		{"fileserver", "other", ""},
	}
	for _, c := range cases {
		got := parseSMBMounts(sampleMounts, &smbPath{host: c.host, share: c.share})
		if got != c.want {
			t.Errorf("%s/%s: got %q, want %q", c.host, c.share, got, c.want)
		}
	}
}

// fakeMac stands in for `mount` and `osascript`: mounted says whether the
// share shows in `mount` output, and a successful osascript mounts it.
type fakeMac struct {
	mounted   bool
	mountErr  error
	osascript []string
}

func (f *fakeMac) run(_ context.Context, name string, args ...string) ([]byte, error) {
	switch name {
	case "mount":
		if f.mounted {
			return []byte("//u@fileserver/mcp%24 on /Volumes/mcp$ (smbfs, nodev, nosuid, mounted by u)\n"), nil
		}
		return []byte("/dev/disk1 on / (apfs, local)\n"), nil
	case "osascript":
		f.osascript = append(f.osascript, strings.Join(args, " "))
		if f.mountErr != nil {
			return nil, f.mountErr
		}
		f.mounted = true
		return nil, nil
	}
	return nil, errors.New("unexpected command " + name)
}

func withFakeMac(t *testing.T, f *fakeMac) {
	old := runCommand
	runCommand = f.run
	t.Cleanup(func() { runCommand = old })
}

func TestResolveConnStringPathDarwinUsesExistingMount(t *testing.T) {
	f := &fakeMac{mounted: true}
	withFakeMac(t, f)
	got, err := resolveConnStringPath("darwin", "smb://fileserver/mcp$/sub/st.conn")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("/Volumes/mcp$", "sub", "st.conn"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if len(f.osascript) != 0 {
		t.Errorf("mounted again although already mounted: %v", f.osascript)
	}
}

func TestResolveConnStringPathDarwinMountsWhenNeeded(t *testing.T) {
	f := &fakeMac{}
	withFakeMac(t, f)
	got, err := resolveConnStringPath("darwin", "smb://fileserver/mcp$/st.conn")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("/Volumes/mcp$", "st.conn"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if want := []string{`-e mount volume "smb://fileserver/mcp$"`}; !reflect.DeepEqual(f.osascript, want) {
		t.Errorf("osascript calls = %q, want %q", f.osascript, want)
	}
}

func TestResolveConnStringPathDarwinReportsAFailedMount(t *testing.T) {
	withFakeMac(t, &fakeMac{mountErr: errors.New("User canceled. (-128)")})
	_, err := resolveConnStringPath("darwin", "smb://fileserver/mcp$/st.conn")
	if err == nil || !strings.Contains(err.Error(), "User canceled") {
		t.Errorf("error = %v, want the mount failure", err)
	}
}
