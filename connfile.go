package main

import (
	"bufio"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// readConnStringFile reads the --conn-string-file connection string. The whole
// file, trimmed, is the connection string; a UTF-8 byte-order mark (which
// Windows Notepad may write) is dropped. Errors name the file but never quote
// its contents, since those usually include a password.
//
// The path may be local, UNC (\\server\share\path, Windows only), or an
// smb://server/share/path URL; see resolveConnStringPath.
func readConnStringFile(p string) (string, error) {
	resolved, err := resolveConnStringPath(runtime.GOOS, p)
	if err != nil {
		return "", fmt.Errorf("--conn-string-file: %w", err)
	}
	b, err := os.ReadFile(resolved)
	if err != nil {
		return "", fmt.Errorf("--conn-string-file: %w", err)
	}
	s := strings.TrimSpace(strings.TrimPrefix(string(b), "\uFEFF"))
	if s == "" {
		return "", fmt.Errorf("--conn-string-file: %s is empty", p)
	}
	return s, nil
}

// smbPath is a parsed smb://[user@]host/share/rest URL.
type smbPath struct {
	user  string
	host  string
	share string
	rest  []string // path segments inside the share, decoded
}

func isSMBURL(s string) bool {
	return len(s) >= 6 && strings.EqualFold(s[:6], "smb://")
}

// parseSMBURL parses smb://[user@]host/share/path/to/file. Segments are
// percent-decoded ("mcp%24" and "mcp$" are the same share). A password in the
// URL is refused: the URL usually sits in a client config or a bundle manifest.
func parseSMBURL(s string) (*smbPath, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s, err)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%s: an smb:// path takes no ?query or #fragment", s)
	}
	p := &smbPath{host: u.Hostname()}
	if u.User != nil {
		if _, has := u.User.Password(); has {
			return nil, fmt.Errorf("smb://%s/...: leave the password out of the URL; the share is opened with the user's own login", u.Host)
		}
		p.user = u.User.Username()
	}
	if p.host == "" {
		return nil, fmt.Errorf("%s: no server name", s)
	}
	var segs []string
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "" {
			continue
		}
		if seg == "." || seg == ".." {
			return nil, fmt.Errorf("%s: . and .. are not allowed", s)
		}
		segs = append(segs, seg)
	}
	if len(segs) < 2 {
		return nil, fmt.Errorf("%s: want smb://server/share/path/to/file", s)
	}
	p.share, p.rest = segs[0], segs[1:]
	return p, nil
}

// unc is the Windows form, \\host\share\rest.
func (p *smbPath) unc() string {
	return `\\` + p.host + `\` + p.share + `\` + strings.Join(p.rest, `\`)
}

// mountURL is the share's URL for macOS's `mount volume`, without the file path.
func (p *smbPath) mountURL() string {
	host := p.host
	if strings.Contains(host, ":") { // IPv6 literal
		host = "[" + host + "]"
	}
	if p.user != "" {
		host = url.PathEscape(p.user) + "@" + host
	}
	return "smb://" + host + "/" + url.PathEscape(p.share)
}

// resolveConnStringPath turns a --conn-string-file value into a path os.ReadFile
// can open on goos. Anything that is not an smb:// URL is used as given, so a
// local path and (on Windows) a \\server\share UNC path work unchanged.
func resolveConnStringPath(goos, p string) (string, error) {
	if !isSMBURL(p) {
		return p, nil
	}
	sp, err := parseSMBURL(p)
	if err != nil {
		return "", err
	}
	switch goos {
	case "windows":
		return sp.unc(), nil
	case "darwin":
		mnt, err := ensureSMBMounted(sp)
		if err != nil {
			return "", err
		}
		return filepath.Join(append([]string{mnt}, sp.rest...)...), nil
	default:
		return "", fmt.Errorf("smb:// paths are supported on Windows and macOS; on %s, mount the share and pass the file's path", goos)
	}
}

// runCommand runs a program and returns its standard output. Tests replace it.
var runCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
	}
	return out, err
}

// smbMountTimeout bounds the mount, which may wait on the macOS sign-in dialog.
var smbMountTimeout = 2 * time.Minute

// ensureSMBMounted returns where sp's share is mounted on macOS, mounting it
// first if it is not. Mounting goes through AppleScript's `mount volume`, the
// same path as Finder's Connect to Server: it uses the keychain or a Kerberos
// ticket, and shows the system sign-in dialog only when neither has a login.
func ensureSMBMounted(sp *smbPath) (string, error) {
	if mnt, err := findSMBMount(sp); err != nil || mnt != "" {
		return mnt, err
	}
	if strings.ContainsAny(sp.mountURL(), `"\`) {
		return "", fmt.Errorf("smb://%s/%s: the server or share name has a character that cannot be mounted", sp.host, sp.share)
	}
	ctx, cancel := context.WithTimeout(context.Background(), smbMountTimeout)
	defer cancel()
	script := `mount volume "` + sp.mountURL() + `"`
	if _, err := runCommand(ctx, "osascript", "-e", script); err != nil {
		return "", fmt.Errorf("mounting %s: %w", sp.mountURL(), err)
	}
	mnt, err := findSMBMount(sp)
	if err != nil {
		return "", err
	}
	if mnt == "" {
		return "", fmt.Errorf("mounted %s, but cannot find where", sp.mountURL())
	}
	return mnt, nil
}

// findSMBMount looks the share up in `mount` output; "" means not mounted.
func findSMBMount(sp *smbPath) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := runCommand(ctx, "mount")
	if err != nil {
		return "", fmt.Errorf("listing mounts: %w", err)
	}
	return parseSMBMounts(string(out), sp), nil
}

// smbMountLine matches a macOS `mount` line for an SMB share:
//
//	//user@fileserver.example.local/mcp%24 on /Volumes/mcp$ (smbfs, nodev, nosuid, mounted by user)
var smbMountLine = regexp.MustCompile(`^//(?:[^@/]*@)?([^/]+)/(.+?) on (.+) \(smbfs[,)]`)

// parseSMBMounts returns the mount point of sp's share in mount output, or "".
// Server names match case-insensitively, and a short name matches its FQDN
// ("fileserver" and "fileserver.example.local"), since the share may have been
// mounted from Finder under either.
func parseSMBMounts(out string, sp *smbPath) string {
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		m := smbMountLine.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		share, err := url.PathUnescape(m[2])
		if err != nil {
			share = m[2]
		}
		if sameHost(m[1], sp.host) && strings.EqualFold(path.Clean(share), sp.share) {
			return m[3]
		}
	}
	return ""
}

func sameHost(a, b string) bool {
	a, b = strings.ToLower(strings.TrimSuffix(a, ".")), strings.ToLower(strings.TrimSuffix(b, "."))
	if a == b {
		return true
	}
	short := func(h string) string { s, _, _ := strings.Cut(h, "."); return s }
	// Only relate a bare name to a dotted one; two different FQDNs are
	// different servers even when their first labels match.
	if strings.Contains(a, ".") != strings.Contains(b, ".") {
		return short(a) == short(b)
	}
	return false
}
