package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestReplaceBinary(t *testing.T) {
	script := []byte("#!/bin/sh\necho cronhop v9.9.9\n") // stands in for the new binary
	var tgz bytes.Buffer
	gz := gzip.NewWriter(&tgz)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "cronhop", Mode: 0o755, Size: int64(len(script)), Typeflag: tar.TypeReg})
	tw.Write(script)
	tw.Close()
	gz.Close()
	file := fmt.Sprintf("cronhop_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	sum := sha256.Sum256(tgz.Bytes())
	sums := hex.EncodeToString(sum[:]) + "  " + file + "\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v9.9.9/checksums.txt":
			w.Write([]byte(sums))
		case "/v9.9.9/" + file:
			w.Write(tgz.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := releaseDownload
	releaseDownload = srv.URL
	defer func() { releaseDownload = old }()

	exe := filepath.Join(t.TempDir(), "cronhop")
	os.WriteFile(exe, []byte("old"), 0o755)
	if err := replaceBinary(context.Background(), exe, "v9.9.9"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); !bytes.Equal(b, script) {
		t.Fatalf("binary not replaced: %q", b)
	}

	sums = strings.Repeat("0", 64) + "  " + file + "\n" // a tampered download is refused, and the binary kept
	os.WriteFile(exe, []byte("old"), 0o755)
	if err := replaceBinary(context.Background(), exe, "v9.9.9"); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("bad checksum: %v", err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Fatal("binary changed despite a bad checksum")
	}
}
