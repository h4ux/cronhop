package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// Auto-update (auto_update = true) installs a new release by itself, the way this copy was installed: Homebrew
// installs are upgraded with brew, and the install script's binary is replaced in place after its checksum is
// checked against the release's checksums.txt, then the process restarts as the new version.

var releaseDownload = "https://github.com/h4ux/cronhop/releases/download"

func anyJobRunning() bool {
	active.Lock()
	defer active.Unlock()
	for _, on := range active.m {
		if on {
			return true
		}
	}
	return false
}

// installUpdate installs release tag. For brew it starts the upgrade in the background and returns; for a plain
// binary it replaces the file and restarts this process (when restart is true), so it only returns on failure.
func installUpdate(ctx context.Context, tag string, restart bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	switch how := howToUpdate(); {
	case strings.HasPrefix(how, "brew upgrade --cask"):
		return brewInBackground("brew upgrade --cask cronhop-app && open -a Cronhop")
	case strings.HasPrefix(how, "brew upgrade"):
		return brewInBackground("brew upgrade cronhop && brew services restart cronhop")
	}
	if err := replaceBinary(ctx, exe, tag); err != nil {
		return err
	}
	log.Printf("updated to %s", tag)
	if !restart {
		return nil
	}
	// Same PID, so systemd and launchd keep tracking it; the scheduler lock is released (close-on-exec) and taken again.
	return syscall.Exec(exe, os.Args, os.Environ())
}

// brewInBackground runs a brew command in its own session, so it survives brew stopping this process.
func brewInBackground(script string) error {
	brew := ""
	for _, p := range []string{"/opt/homebrew/bin/brew", "/usr/local/bin/brew", "/home/linuxbrew/.linuxbrew/bin/brew"} {
		if _, err := os.Stat(p); err == nil {
			brew = p
			break
		}
	}
	if brew == "" {
		return errors.New("brew not found")
	}
	logf, _ := os.OpenFile(filepath.Join(stateDir(), "update.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	cmd := exec.Command("/bin/sh", "-c", strings.ReplaceAll(script, "brew ", brew+" "))
	cmd.Env = append(os.Environ(), "HOMEBREW_NO_AUTO_UPDATE=", "PATH="+filepath.Dir(brew)+":/usr/bin:/bin:/usr/sbin:/sbin")
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// replaceBinary downloads tag's archive for this OS and CPU, checks it against checksums.txt and swaps it in.
func replaceBinary(ctx context.Context, exe, tag string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	file := fmt.Sprintf("cronhop_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	sums, err := download(ctx, releaseDownload+"/"+tag+"/checksums.txt", 1<<20)
	if err != nil {
		return err
	}
	want := ""
	for _, line := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == file {
			want = f[0]
		}
	}
	if want == "" {
		return fmt.Errorf("%s isn't in the release's checksums", file)
	}
	archive, err := download(ctx, releaseDownload+"/"+tag+"/"+file, 200<<20)
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(archive); hex.EncodeToString(sum[:]) != want {
		return errors.New("checksum mismatch; not installing")
	}
	bin, err := untarFile(archive, "cronhop")
	if err != nil {
		return err
	}
	tmp := exe + ".new"
	if err := os.WriteFile(tmp, bin, 0o755); err != nil {
		return fmt.Errorf("can't write next to %s: %w", exe, err)
	}
	if out, err := exec.Command(tmp, "version").Output(); err != nil || !strings.Contains(string(out), strings.TrimPrefix(tag, "v")) {
		os.Remove(tmp)
		return fmt.Errorf("the downloaded binary doesn't run here (%v)", err)
	}
	return os.Rename(tmp, exe)
}

func download(ctx context.Context, url string, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "cronhop")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: %s", filepath.Base(url), resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, max))
}

func untarFile(archive []byte, name string) ([]byte, error) {
	gz, err := gzip.NewReader(strings.NewReader(string(archive)))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err != nil {
			return nil, fmt.Errorf("no %s in the archive", name)
		}
		if filepath.Base(h.Name) == name && h.Typeflag == tar.TypeReg {
			return io.ReadAll(io.LimitReader(tr, 200<<20))
		}
	}
}
